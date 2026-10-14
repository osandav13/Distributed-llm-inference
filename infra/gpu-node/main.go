package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	massedComputeBaseURL = "https://vm.massedcompute.com/api/v1"
)

type options struct {
	stack         string
	instanceName  string
	sshPrivateKey string
	sshKeyName    string
	bootTimeout   time.Duration
}

func main() {
	homeDir, _ := os.UserHomeDir()

	var opts options
	flag.StringVar(&opts.stack, "stack", "dev", "pulumi stack to read outputs/config from")
	flag.StringVar(&opts.instanceName, "name", "hybrid-gpu-node", "instance name, also used as tailscale hostname")
	flag.StringVar(&opts.sshPrivateKey, "ssh-private-key", filepath.Join(homeDir, ".ssh", "id_ed25519"), "private key used to ssh into the instance; <path>.pub is registered with massed compute")
	flag.StringVar(&opts.sshKeyName, "ssh-key-name", "llm-inference", "name of the ssh key registered with massed compute")
	flag.DurationVar(&opts.bootTimeout, "wait", 30*time.Minute, "how long to wait for the instance to boot and accept ssh")
	flag.Parse()

	apiKey := os.Getenv("MASSED_COMPUTE_API_KEY")
	if apiKey == "" {
		log.Fatal("MASSED_COMPUTE_API_KEY must be set")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	client := &massedComputeClient{apiKey: apiKey, httpClient: &http.Client{Timeout: 60 * time.Second}}

	if err := provision(ctx, client, opts); err != nil {
		log.Fatal(err)
	}
}

func provision(ctx context.Context, client *massedComputeClient, opts options) error {
	nodeConfig, err := readNodeConfig(ctx, opts.stack)
	if err != nil {
		return err
	}

	instance, err := client.findInstanceByName(ctx, opts.instanceName)
	if err != nil {
		return err
	}

	if instance != nil {
		log.Printf("instance %q already exists (uuid=%s, status=%s), skipping launch", opts.instanceName, instance.UUID, instance.Status)
	} else {
		instanceUUID, err := launch(ctx, client, opts, nodeConfig)
		if err != nil {
			return err
		}
		instance = &instanceDetails{UUID: instanceUUID}
	}

	bootCtx, cancelBoot := context.WithTimeout(ctx, opts.bootTimeout)
	defer cancelBoot()

	instance, err = waitForBoot(bootCtx, client, instance.UUID)
	if err != nil {
		return err
	}
	log.Printf("instance %s booted: ssh %s@%s", instance.UUID, instance.Username, instance.IP)
	return nil
}

func launch(ctx context.Context, client *massedComputeClient, opts options, nodeConfig nodeConfigValues) (string, error) {
	if err := client.ensureProductAvailable(ctx, nodeConfig.productName); err != nil {
		return "", err
	}

	imageID, err := client.resolveImageID(ctx, nodeConfig.imageName)
	if err != nil {
		return "", err
	}

	publicKey, err := os.ReadFile(opts.sshPrivateKey + ".pub")
	if err != nil {
		return "", fmt.Errorf("read ssh public key: %w", err)
	}
	if err := client.ensureSSHKey(ctx, opts.sshKeyName, strings.TrimSpace(string(publicKey))); err != nil {
		return "", err
	}

	instanceUUID, err := client.launchInstance(ctx, launchRequest{
		ImageID:      imageID,
		ProductName:  nodeConfig.productName,
		RegionName:   nodeConfig.regionName,
		InstanceName: opts.instanceName,
		SSHKeys:      []string{opts.sshKeyName},
	})
	if err != nil {
		return "", err
	}
	log.Printf("launched instance %s (%s, image %d, region %s)", instanceUUID, nodeConfig.productName, imageID, nodeConfig.regionName)
	return instanceUUID, nil
}

// waitForBoot polls the instance until it has an ip and the os reports booted.
func waitForBoot(ctx context.Context, client *massedComputeClient, instanceUUID string) (*instanceDetails, error) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		instance, err := client.getInstance(ctx, instanceUUID)
		if err != nil {
			return nil, err
		}
		if instance.Status == "terminated" {
			return nil, fmt.Errorf("instance %s was terminated while waiting for boot", instanceUUID)
		}
		if instance.IP != "" && instance.OSBooted == 1 {
			return instance, nil
		}
		log.Printf("instance %s status=%s os_booted=%d ip=%q, waiting", instanceUUID, instance.Status, instance.OSBooted, instance.IP)

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for instance %s to boot: %w", instanceUUID, ctx.Err())
		case <-ticker.C:
		}
	}
}

// node config

type nodeConfigValues struct {
	clusterName           string
	awsRegion             string
	k8sVersion            string
	remoteNodeNetworkCidr string
	productName           string
	imageName             string
	regionName            string
	activationID          string
	activationCode        string
	tailscaleAuthKey      string
}

func readNodeConfig(ctx context.Context, stackName string) (nodeConfigValues, error) {
	var nodeConfig nodeConfigValues
	var err error

	requiredValues := []struct {
		destination *string
		pulumiArgs  []string
	}{
		{&nodeConfig.clusterName, []string{"stack", "output", "eksClusterName"}},
		{&nodeConfig.awsRegion, []string{"config", "get", "aws:region"}},
		{&nodeConfig.k8sVersion, []string{"config", "get", "eksVersion"}},
		{&nodeConfig.remoteNodeNetworkCidr, []string{"config", "get", "remoteNodeNetworkCidr"}},
		{&nodeConfig.productName, []string{"config", "get", "gpuNodeInstanceType"}},
		{&nodeConfig.imageName, []string{"config", "get", "gpuNodeImage"}},
	}
	for _, value := range requiredValues {
		if *value.destination, err = runCommand(ctx, "pulumi", append(value.pulumiArgs, "--stack", stackName)...); err != nil {
			return nodeConfig, err
		}
	}

	nodeConfig.regionName, err = runCommand(ctx, "pulumi", "config", "get", "massedComputeRegion", "--stack", stackName)
	if err != nil || nodeConfig.regionName == "" {
		nodeConfig.regionName = "any"
	}

	if nodeConfig.activationID, err = ssmParameter(ctx, nodeConfig.awsRegion, "/llm-inference/hybrid-gpu-node-activation-id"); err != nil {
		return nodeConfig, err
	}
	activationCodeParameter := fmt.Sprintf("/llm-inference/hybrid-gpu-node-%s-activation-code", nodeConfig.activationID)
	if nodeConfig.activationCode, err = ssmParameter(ctx, nodeConfig.awsRegion, activationCodeParameter); err != nil {
		return nodeConfig, err
	}
	if nodeConfig.tailscaleAuthKey, err = ssmParameter(ctx, nodeConfig.awsRegion, "/llm-inference/tailscale-authkey"); err != nil {
		return nodeConfig, err
	}
	return nodeConfig, nil
}

func ssmParameter(ctx context.Context, awsRegion, parameterName string) (string, error) {
	return runCommand(ctx, "aws", "ssm", "get-parameter",
		"--name", parameterName,
		"--with-decryption",
		"--query", "Parameter.Value",
		"--output", "text",
		"--region", awsRegion)
}

func runCommand(ctx context.Context, program string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	command := exec.CommandContext(ctx, program, args...)
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", program, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// massed compute api client

type massedComputeClient struct {
	apiKey     string
	httpClient *http.Client
}

// stringOrNumber decodes fields the api returns as either a json string or number
// (e.g. password, price_hr).
type stringOrNumber string

func (value *stringOrNumber) UnmarshalJSON(raw []byte) error {
	if string(raw) == "null" {
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		*value = stringOrNumber(text)
		return nil
	}
	*value = stringOrNumber(raw)
	return nil
}

type instanceDetails struct {
	UUID     string         `json:"uuid"`
	Name     string         `json:"name"`
	IP       string         `json:"ip"`
	Username string         `json:"username"`
	Password stringOrNumber `json:"password"`
	Status   string         `json:"status"`
	OSBooted int            `json:"os_booted"`
	Active   int            `json:"active"`
}

type launchRequest struct {
	ImageID      int      `json:"imageId"`
	ProductName  string   `json:"productName"`
	RegionName   string   `json:"regionName"`
	InstanceName string   `json:"instanceName"`
	SSHKeys      []string `json:"sshKeys"`
}

type gpuInventoryResponse struct {
	GPUInventory map[string]struct {
		InstanceType struct {
			Name              string `json:"name"`
			Description       string `json:"description"`
			PriceCentsPerHour int    `json:"price_cents_per_hour"`
		} `json:"instance_type"`
		RegionsWithCapacity []struct {
			Name string `json:"name"`
		} `json:"regions_with_capacity_available"`
		CapacityAvailable int `json:"capacity_available"`
	} `json:"gpu_inventory"`
}

type imagesResponse struct {
	Images []struct {
		ID          int    `json:"vm_image_id"`
		Name        string `json:"vm_image_name"`
		Description string `json:"vm_image_description"`
	} `json:"images"`
}

type sshKeysResponse struct {
	SSHKeys []struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		PublicKey string `json:"public_key"`
	} `json:"sshKeys"`
}

func (client *massedComputeClient) ensureProductAvailable(ctx context.Context, productName string) error {
	var inventory gpuInventoryResponse
	if err := client.do(ctx, http.MethodGet, "/gpu-inventory", nil, &inventory); err != nil {
		return err
	}

	var availableProducts []string
	for _, product := range inventory.GPUInventory {
		if product.CapacityAvailable == 0 {
			continue
		}
		if product.InstanceType.Name == productName {
			log.Printf("product %s (%s) has capacity %d at $%.2f/hr", productName, product.InstanceType.Description,
				product.CapacityAvailable, float64(product.InstanceType.PriceCentsPerHour)/100)
			return nil
		}
		availableProducts = append(availableProducts, product.InstanceType.Name)
	}
	slices.Sort(availableProducts)
	return fmt.Errorf("product %q has no capacity; available products: %s", productName, strings.Join(availableProducts, ", "))
}

// resolveImageID accepts either a numeric image id or an exact image name.
func (client *massedComputeClient) resolveImageID(ctx context.Context, imageNameOrID string) (int, error) {
	var images imagesResponse
	if err := client.do(ctx, http.MethodGet, "/images", nil, &images); err != nil {
		return 0, err
	}

	requestedID, idErr := strconv.Atoi(imageNameOrID)
	var imageNames []string
	for _, image := range images.Images {
		if (idErr == nil && image.ID == requestedID) || image.Name == imageNameOrID {
			return image.ID, nil
		}
		imageNames = append(imageNames, fmt.Sprintf("%d=%q", image.ID, image.Name))
	}
	return 0, fmt.Errorf("image %q not found; available images: %s", imageNameOrID, strings.Join(imageNames, ", "))
}

// ensureSSHKey registers the public key under keyName unless it already exists.
func (client *massedComputeClient) ensureSSHKey(ctx context.Context, keyName, publicKey string) error {
	var existingKeys sshKeysResponse
	if err := client.do(ctx, http.MethodGet, "/ssh-keys", nil, &existingKeys); err != nil {
		return err
	}
	for _, existingKey := range existingKeys.SSHKeys {
		if existingKey.Name != keyName {
			continue
		}
		if sameKeyMaterial(existingKey.PublicKey, publicKey) {
			return nil
		}
		return fmt.Errorf("ssh key %q is already registered with a different public key; pass a different -ssh-key-name", keyName)
	}

	request := map[string]string{"name": keyName, "publicKey": publicKey}
	if err := client.do(ctx, http.MethodPost, "/ssh-keys", request, nil); err != nil {
		return err
	}
	log.Printf("registered ssh key %q", keyName)
	return nil
}

// sameKeyMaterial compares the key type and body, ignoring the trailing comment.
func sameKeyMaterial(firstKey, secondKey string) bool {
	firstFields, secondFields := strings.Fields(firstKey), strings.Fields(secondKey)
	return len(firstFields) >= 2 && len(secondFields) >= 2 &&
		firstFields[0] == secondFields[0] && firstFields[1] == secondFields[1]
}

func (client *massedComputeClient) launchInstance(ctx context.Context, request launchRequest) (string, error) {
	var response struct {
		Response string `json:"response"`
	}
	if err := client.do(ctx, http.MethodPost, "/instance/launch", request, &response); err != nil {
		return "", err
	}
	if response.Response == "" {
		return "", errors.New("launch returned no instance uuid")
	}
	return response.Response, nil
}

func (client *massedComputeClient) getInstance(ctx context.Context, instanceUUID string) (*instanceDetails, error) {
	var response struct {
		RunningInstance instanceDetails `json:"runningInstance"`
	}
	if err := client.do(ctx, http.MethodGet, "/instance/"+url.PathEscape(instanceUUID), nil, &response); err != nil {
		return nil, err
	}
	return &response.RunningInstance, nil
}

// findInstanceByName returns the non-terminated instance with the given name so
// re-running the program after `pulumi up` does not launch a second instance.
func (client *massedComputeClient) findInstanceByName(ctx context.Context, instanceName string) (*instanceDetails, error) {
	var response struct {
		RunningInstances []instanceDetails `json:"runningInstances"`
	}
	if err := client.do(ctx, http.MethodGet, "/instance", nil, &response); err != nil {
		return nil, err
	}
	for _, instance := range response.RunningInstances {
		if instance.Name == instanceName && instance.Status != "terminated" {
			return &instance, nil
		}
	}
	return nil, nil
}

func (client *massedComputeClient) terminateInstance(ctx context.Context, instanceUUID string) error {
	request := map[string][]string{"instanceUuids": {instanceUUID}}
	return client.do(ctx, http.MethodPost, "/instance/terminate", request, nil)
}

// do sends a request and retries 429/5xx responses with exponential backoff.
func (client *massedComputeClient) do(ctx context.Context, method, path string, requestBody, responseBody any) error {
	var payload []byte
	if requestBody != nil {
		var err error
		if payload, err = json.Marshal(requestBody); err != nil {
			return err
		}
	}

	const maxAttempts = 5
	backoff := 2 * time.Second
	for attempt := 1; ; attempt++ {
		request, err := http.NewRequestWithContext(ctx, method, massedComputeBaseURL+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		request.Header.Set("Authorization", "Bearer "+client.apiKey)
		request.Header.Set("Accept", "application/json")
		if requestBody != nil {
			request.Header.Set("Content-Type", "application/json")
		}

		response, err := client.httpClient.Do(request)
		if err != nil {
			return fmt.Errorf("%s %s: %w", method, path, err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return fmt.Errorf("%s %s: read body: %w", method, path, err)
		}

		retryable := response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500
		if retryable && attempt < maxAttempts {
			log.Printf("%s %s returned %d, retrying in %s (attempt %d/%d)", method, path, response.StatusCode, backoff, attempt, maxAttempts)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
			continue
		}

		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return fmt.Errorf("%s %s: %s: %s", method, path, response.Status, strings.TrimSpace(string(body)))
		}
		if responseBody == nil || len(body) == 0 {
			return nil
		}
		if err := json.Unmarshal(body, responseBody); err != nil {
			return fmt.Errorf("%s %s: decode response: %w", method, path, err)
		}
		return nil
	}
}
