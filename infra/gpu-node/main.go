// provisions or terminates a GPU instance and bootstraps it over ssh so it joins
// the EKS cluster created by pulumi as a hybrid node. Before bootstrapping, the
// kernel is moved onto the version the nvidia driver branch ships prebuilt
// modules for, the matching driver is installed and the instance is rebooted
// into that kernel.
//
// The gpu product, os image and driver branch come from pulumi config:
//
//	pulumi config set gpuNodeInstanceType gpu_1x_l40
//	pulumi config set gpuNodeImage <image name or id>
//	pulumi config set nvidiaGPUDriverBranch 580
//	pulumi config set massedComputeRegion any                  # optional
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
	"net"
	"net/http"
	"net/netip"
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
	remoteScriptDir      = "/tmp"
	driverRebootExitCode = 100
)

type options struct {
	stack               string
	instanceName        string
	sshPrivateKey       string
	sshKeyName          string
	sshUser             string
	kernelUpdateScript  string
	driverInstallScript string
	bootstrapScript     string
	bootTimeout         time.Duration
	skipBootstrap       bool
	destroy             bool
}

func main() {
	homeDir, _ := os.UserHomeDir()

	var opts options
	flag.StringVar(&opts.stack, "stack", "dev", "pulumi stack to read outputs/config from")
	flag.StringVar(&opts.instanceName, "name", "hybrid-gpu-node", "instance name, also used as tailscale hostname")
	flag.StringVar(&opts.sshPrivateKey, "ssh-private-key", filepath.Join(homeDir, ".ssh", "id_ed25519"), "private key used to ssh into the instance; <path>.pub is registered with massed compute")
	flag.StringVar(&opts.sshKeyName, "ssh-key-name", "llm inference", "name of the ssh key registered with massed compute")
	flag.StringVar(&opts.sshUser, "ssh-user", "", "override the ssh username returned by the api")
	flag.StringVar(&opts.kernelUpdateScript, "kernel-update-script", "scripts/hybrid-gpu-node-kernel-update.sh", "script run on the instance over ssh to move it onto the kernel the nvidia driver is prebuilt for")
	flag.StringVar(&opts.driverInstallScript, "driver-install-script", "scripts/hybrid-gpu-node-driver-install.sh", "script run on the instance over ssh after the kernel update to install the nvidia driver and reboot")
	flag.StringVar(&opts.bootstrapScript, "bootstrap-script", "scripts/hybrid-gpu-node-bootstrap.sh", "bootstrap script template run on the instance over ssh")
	flag.DurationVar(&opts.bootTimeout, "wait", 30*time.Minute, "how long to wait for the instance to boot and accept ssh")
	flag.BoolVar(&opts.skipBootstrap, "skip-bootstrap", false, "only provision the instance, do not run the bootstrap script")
	flag.BoolVar(&opts.destroy, "destroy", false, "terminate the instance instead of creating it")
	flag.Parse()

	apiKey := os.Getenv("MASSED_COMPUTE_API_KEY")
	if apiKey == "" {
		log.Fatal("MASSED_COMPUTE_API_KEY must be set")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	client := &massedComputeClient{apiKey: apiKey, httpClient: &http.Client{Timeout: 60 * time.Second}}

	var err error
	if opts.destroy {
		err = destroy(ctx, client, opts)
	} else {
		err = provision(ctx, client, opts)
	}
	if err != nil {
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
	if opts.sshUser != "" {
		instance.Username = opts.sshUser
	}
	log.Printf("instance %s booted: ssh %s@%s", instance.UUID, instance.Username, instance.IP)

	if opts.skipBootstrap {
		return nil
	}

	remote := sshTarget{user: instance.Username, host: instance.IP, privateKey: opts.sshPrivateKey}
	sudoPassword := string(instance.Password)
	if err := waitForSSH(bootCtx, remote); err != nil {
		return err
	}

	kernelUpdateScript, err := renderScript(opts.kernelUpdateScript, opts, nodeConfig)
	if err != nil {
		return err
	}
	if err := runRemoteScript(ctx, remote, opts.kernelUpdateScript, kernelUpdateScript, sudoPassword); err != nil {
		return err
	}

	if err := installDriver(ctx, remote, opts, nodeConfig, sudoPassword); err != nil {
		return err
	}

	bootstrapScript, err := renderScript(opts.bootstrapScript, opts, nodeConfig)
	if err != nil {
		return err
	}
	if err := runRemoteScript(ctx, remote, opts.bootstrapScript, bootstrapScript, sudoPassword); err != nil {
		return err
	}
	log.Printf("instance %s bootstrapped; it should appear in `kubectl get nodes` shortly", instance.UUID)
	return writeGitHubOutput("gpu_node_ip", instance.IP)
}

func writeGitHubOutput(name, value string) error {
	outputPath := os.Getenv("GITHUB_OUTPUT")
	if outputPath == "" {
		return nil
	}
	outputFile, err := os.OpenFile(outputPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open GITHUB_OUTPUT: %w", err)
	}
	if _, err := fmt.Fprintf(outputFile, "%s=%s\n", name, value); err != nil {
		outputFile.Close()
		return fmt.Errorf("write GITHUB_OUTPUT: %w", err)
	}
	return outputFile.Close()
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

func destroy(ctx context.Context, client *massedComputeClient, opts options) error {
	instance, err := client.findInstanceByName(ctx, opts.instanceName)
	if err != nil {
		return err
	}
	if instance == nil {
		log.Printf("no instance named %q, nothing to terminate", opts.instanceName)
		return nil
	}
	if err := client.terminateInstance(ctx, instance.UUID); err != nil {
		return err
	}
	log.Printf("terminated instance %s; remember to `kubectl delete node` the hybrid node", instance.UUID)
	return nil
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
		if strings.EqualFold(instance.Status, "terminated") {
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

// ssh

type sshTarget struct {
	user       string
	host       string
	privateKey string
}

func (target sshTarget) command(ctx context.Context, remoteCommand string) *exec.Cmd {
	return exec.CommandContext(ctx, "ssh",
		"-i", target.privateKey,
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=10",
		target.user+"@"+target.host,
		remoteCommand)
}

// waitForSSH retries until sshd accepts our key; it usually lags os_booted.
func waitForSSH(ctx context.Context, target sshTarget) error {
	sshAddress := net.JoinHostPort(target.host, "22")
	for attempt := 1; ; attempt++ {
		connection, dialErr := net.DialTimeout("tcp", sshAddress, 5*time.Second)
		if dialErr == nil {
			connection.Close()
			output, sshErr := target.command(ctx, "true").CombinedOutput()
			if sshErr == nil {
				return nil
			}
			log.Printf("ssh to %s not ready (attempt %d): %s", sshAddress, attempt, strings.TrimSpace(string(output)))
		} else {
			log.Printf("port 22 on %s not open yet (attempt %d)", target.host, attempt)
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for ssh on %s: %w", sshAddress, ctx.Err())
		case <-time.After(10 * time.Second):
		}
	}
}

// waitForReboot waits until ssh answers from a boot other than previousBootID.
func waitForReboot(ctx context.Context, target sshTarget, previousBootID string) error {
	for attempt := 1; ; attempt++ {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s to reboot: %w", target.host, ctx.Err())
		case <-time.After(10 * time.Second):
		}

		output, err := target.command(ctx, "cat /proc/sys/kernel/random/boot_id").Output()
		if err == nil && strings.TrimSpace(string(output)) != previousBootID {
			return nil
		}
		log.Printf("waiting for %s to come back from reboot (attempt %d)", target.host, attempt)
	}
}

func installDriver(ctx context.Context, target sshTarget, opts options, nodeConfig nodeConfigValues, sudoPassword string) error {
	script, err := renderScript(opts.driverInstallScript, opts, nodeConfig)
	if err != nil {
		return err
	}

	bootID, err := target.command(ctx, "cat /proc/sys/kernel/random/boot_id").Output()
	if err != nil {
		return fmt.Errorf("read boot id: %w", err)
	}

	err = runRemoteScript(ctx, target, opts.driverInstallScript, script, sudoPassword)
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != driverRebootExitCode {
		return err
	}

	log.Printf("kernel and driver installed, waiting for %s to reboot", target.host)
	rebootCtx, cancelReboot := context.WithTimeout(ctx, opts.bootTimeout)
	defer cancelReboot()
	if err := waitForReboot(rebootCtx, target, strings.TrimSpace(string(bootID))); err != nil {
		return err
	}

	if err := runRemoteScript(ctx, target, opts.driverInstallScript, script, sudoPassword); err != nil {
		return fmt.Errorf("driver is not loaded on the target kernel after reboot: %w", err)
	}
	return nil
}

// runRemoteScript uploads the rendered script over ssh stdin
func runRemoteScript(ctx context.Context, target sshTarget, localScriptPath, script, sudoPassword string) error {
	scriptName := filepath.Base(localScriptPath)
	remoteScriptPath := remoteScriptDir + "/" + scriptName

	upload := target.command(ctx, fmt.Sprintf("umask 077 && cat > %s", remoteScriptPath))
	upload.Stdin = strings.NewReader(script)
	if output, err := upload.CombinedOutput(); err != nil {
		return fmt.Errorf("upload %s: %w: %s", scriptName, err, strings.TrimSpace(string(output)))
	}

	// sudo -S reads the password from stdin when one is required and ignores it otherwise.
	execute := target.command(ctx, fmt.Sprintf(
		`sudo -S -p '' bash %[1]s; exit_code=$?; rm -f %[1]s; exit $exit_code`, remoteScriptPath))
	execute.Stdin = strings.NewReader(sudoPassword + "\n")
	execute.Stdout = os.Stdout
	execute.Stderr = os.Stderr
	if err := execute.Run(); err != nil {
		return fmt.Errorf("run %s: %w", scriptName, err)
	}
	return nil
}

// node config

type nodeConfigValues struct {
	clusterName           string
	awsRegion             string
	k8sVersion            string
	remoteNodeNetworkCidr string
	productName           string
	imageName             string
	nvidiaDriverBranch    string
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
		{&nodeConfig.awsRegion, []string{"stack", "output", "awsRegion"}},
		{&nodeConfig.k8sVersion, []string{"stack", "output", "eksVersion"}},
		{&nodeConfig.remoteNodeNetworkCidr, []string{"stack", "output", "remoteNodeNetworkCidr"}},
		{&nodeConfig.productName, []string{"config", "get", "gpuNodeInstanceType"}},
		{&nodeConfig.imageName, []string{"config", "get", "gpuNodeImage"}},
		{&nodeConfig.nvidiaDriverBranch, []string{"config", "get", "nvidiaGPUDriverBranch"}},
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

func renderScript(scriptPath string, opts options, nodeConfig nodeConfigValues) (string, error) {
	scriptTemplate, err := os.ReadFile(scriptPath)
	if err != nil {
		return "", err
	}

	nodeCidr, err := netip.ParsePrefix(nodeConfig.remoteNodeNetworkCidr)
	if err != nil {
		return "", fmt.Errorf("parse remoteNodeNetworkCidr: %w", err)
	}

	replacer := strings.NewReplacer(
		"__TAILSCALE_AUTH_KEY__", nodeConfig.tailscaleAuthKey,
		"__NODE_HOSTNAME__", opts.instanceName,
		"__NODE_IP__", nodeCidr.Addr().String(),
		"__NODE_CIDR__", nodeCidr.String(),
		"__CLUSTER_NAME__", nodeConfig.clusterName,
		"__AWS_REGION__", nodeConfig.awsRegion,
		"__K8S_VERSION__", nodeConfig.k8sVersion,
		"__SSM_ACTIVATION_ID__", nodeConfig.activationID,
		"__SSM_ACTIVATION_CODE__", nodeConfig.activationCode,
		"__NVIDIA_DRIVER_BRANCH__", nodeConfig.nvidiaDriverBranch,
	)
	return replacer.Replace(string(scriptTemplate)), nil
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
	// the single instance endpoint also wraps the instance in a runningInstances list
	var response struct {
		RunningInstances []instanceDetails `json:"runningInstances"`
	}
	if err := client.do(ctx, http.MethodGet, "/instance/"+url.PathEscape(instanceUUID), nil, &response); err != nil {
		return nil, err
	}
	for _, instance := range response.RunningInstances {
		if instance.UUID == instanceUUID {
			return &instance, nil
		}
	}
	return nil, fmt.Errorf("get instance %s: not found in response (%d instances returned)", instanceUUID, len(response.RunningInstances))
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
		if instance.Name == instanceName && !strings.EqualFold(instance.Status, "terminated") {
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
