package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/pulumi/pulumi-aws/sdk/v6/go/aws/ec2"
	"github.com/pulumi/pulumi-aws/sdk/v6/go/aws/eks"
	"github.com/pulumi/pulumi-aws/sdk/v6/go/aws/iam"
	"github.com/pulumi/pulumi-aws/sdk/v6/go/aws/ssm"
	"github.com/pulumi/pulumi-command/sdk/go/command/local"
	"github.com/pulumi/pulumi-random/sdk/v4/go/random"
	"github.com/pulumi/pulumi-tailscale/sdk/go/tailscale"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

func main() {
	pulumi.Run(func(ctx *pulumi.Context) error {
		cfg := config.New(ctx, "")
		awsCfg := config.New(ctx, "aws")
		awsRegion := awsCfg.Require("region")
		awsAccountID := cfg.Require("awsAccountID")
		vpcCidr := cfg.Require("vpcCidr")
		subnetCidrOne := cfg.Require("subnetCidr1")
		subnetCidrTwo := cfg.Require("subnetCidr2")
		remoteNodeNetworkCidr := cfg.Require("remoteNodeNetworkCidr")
		remotePodNetworkCidr := cfg.Require("remotePodNetworkCidr")
		tailscaleReservedIPRange := cfg.Require("tailscaleReservedIPRange")
		nodeInstanceType := cfg.Require("nodeInstanceType")
		eksVersion := cfg.Require("eksVersion")
		ciliumVersion := cfg.Require("ciliumVersion")
		adminUserArn := cfg.Get("adminUserArn")
		readOnlyUserArn := cfg.Get("readOnlyUserArn")
		eksExternalSecretsOperatorRoleArn := cfg.Get("eksExternalSecretsOperatorRoleArn")

		scriptPath := filepath.Join("./scripts/", "tailscale-router-bootstrap.sh")
		scriptBytes, err := os.ReadFile(scriptPath)
		if err != nil {
			return err
		}

		//networking
		vpc, err := ec2.NewVpc(ctx, "main-vpc", &ec2.VpcArgs{
			CidrBlock:          pulumi.String(vpcCidr),
			EnableDnsSupport:   pulumi.Bool(true),
			EnableDnsHostnames: pulumi.Bool(true),
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("main-vpc"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		})
		if err != nil {
			return err
		}

		igw, err := ec2.NewInternetGateway(ctx, "main-igw", &ec2.InternetGatewayArgs{
			VpcId: vpc.ID(),
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("main-igw"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		})
		if err != nil {
			return err
		}

		routeTable, err := ec2.NewRouteTable(ctx, "main-route-table", &ec2.RouteTableArgs{
			VpcId: vpc.ID(),
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("main-route-table"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		})
		if err != nil {
			return err
		}

		_, err = ec2.NewRoute(ctx, "remote-node-cidr-route", &ec2.RouteArgs{
			RouteTableId:         routeTable.ID(),
			DestinationCidrBlock: pulumi.String("0.0.0.0/0"),
			GatewayId:            igw.ID(),
		})
		if err != nil {
			return err
		}

		subnetOne, err := ec2.NewSubnet(ctx, "main-subnet", &ec2.SubnetArgs{
			VpcId:               vpc.ID(),
			CidrBlock:           pulumi.String(subnetCidrOne),
			AvailabilityZone:    pulumi.String(awsRegion + "a"),
			MapPublicIpOnLaunch: pulumi.Bool(true),
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("main-subnet"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		})
		if err != nil {
			return err
		}
		subnetTwo, err := ec2.NewSubnet(ctx, "secondary-subnet", &ec2.SubnetArgs{
			VpcId:               vpc.ID(),
			CidrBlock:           pulumi.String(subnetCidrTwo),
			AvailabilityZone:    pulumi.String(awsRegion + "b"),
			MapPublicIpOnLaunch: pulumi.Bool(true),
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("secondary-subnet"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		})
		if err != nil {
			return err
		}

		_, err = ec2.NewRouteTableAssociation(ctx, "main-route-table-association", &ec2.RouteTableAssociationArgs{
			RouteTableId: routeTable.ID(),
			SubnetId:     subnetOne.ID(),
		}, pulumi.DependsOn([]pulumi.Resource{
			routeTable,
			subnetOne,
		}))
		if err != nil {
			return err
		}
		_, err = ec2.NewRouteTableAssociation(ctx, "main-route-table-association-two", &ec2.RouteTableAssociationArgs{
			RouteTableId: routeTable.ID(),
			SubnetId:     subnetTwo.ID(),
		}, pulumi.DependsOn([]pulumi.Resource{
			routeTable,
			subnetTwo,
		}))
		if err != nil {
			return err
		}

		// eks iam

		clusterIAMPolicyJSON, err := json.Marshal(map[string]interface{}{
			"Version": "2012-10-17",
			"Statement": []map[string]interface{}{
				map[string]interface{}{
					"Action": []string{
						"sts:AssumeRole",
						"sts:TagSession",
					},
					"Effect": "Allow",
					"Principal": map[string]string{
						"Service": "eks.amazonaws.com",
					},
				},
			},
		})

		clusterIAMRole, err := iam.NewRole(ctx, "main-cluster-role", &iam.RoleArgs{
			Name:             pulumi.String("eks-cluster-role"),
			AssumeRolePolicy: pulumi.String(string(clusterIAMPolicyJSON)),
		})
		if err != nil {
			return err
		}

		clusterPolicyAttachment, err := iam.NewRolePolicyAttachment(ctx, "cluster_AmazonEKSClusterPolicy", &iam.RolePolicyAttachmentArgs{
			PolicyArn: pulumi.String("arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"),
			Role:      clusterIAMRole.Name,
		})
		if err != nil {
			return err
		}

		nodeIAMPolicyJSON, err := json.Marshal(map[string]interface{}{
			"Statement": []map[string]interface{}{
				map[string]interface{}{
					"Action": "sts:AssumeRole",
					"Effect": "Allow",
					"Principal": map[string]string{
						"Service": "ec2.amazonaws.com",
					},
				},
			},
			"Version": "2012-10-17",
		})
		if err != nil {
			return err
		}
		nodeRole, err := iam.NewRole(ctx, "main-node-role", &iam.RoleArgs{
			Name:             pulumi.String("eks-node-role"),
			AssumeRolePolicy: pulumi.String(string(nodeIAMPolicyJSON)),
		})
		if err != nil {
			return err
		}

		workerNodePolicyAttachment, err := iam.NewRolePolicyAttachment(ctx, "AmazonEKSWorkerNodePolicy", &iam.RolePolicyAttachmentArgs{
			PolicyArn: pulumi.String("arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy"),
			Role:      nodeRole.Name,
		})
		if err != nil {
			return err
		}
		cnIPolicyAttachment, err := iam.NewRolePolicyAttachment(ctx, "AmazonEKS_CNI_Policy", &iam.RolePolicyAttachmentArgs{
			PolicyArn: pulumi.String("arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy"),
			Role:      nodeRole.Name,
		})
		if err != nil {
			return err
		}
		containerRegistryReadOnlyPolicyAttachment, err := iam.NewRolePolicyAttachment(ctx, "AmazonEC2ContainerRegistryReadOnly", &iam.RolePolicyAttachmentArgs{
			PolicyArn: pulumi.String("arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly"),
			Role:      nodeRole.Name,
		})
		if err != nil {
			return err
		}

		eksHybridNodeTrustPolicyJSON, err := json.Marshal(map[string]interface{}{
			"Version": "2012-10-17",
			"Statement": []map[string]interface{}{
				{
					"Sid":    "",
					"Effect": "Allow",
					"Principal": map[string]string{
						"Service": "ssm.amazonaws.com",
					},
					"Action": "sts:AssumeRole",
					"Condition": map[string]map[string]string{
						"StringEquals": {
							"aws:SourceAccount": awsAccountID,
						},
						"ArnEquals": {
							"aws:SourceArn": fmt.Sprintf("arn:aws:ssm:%s:%s:*", awsRegion, awsAccountID),
						},
					},
				},
			},
		})
		if err != nil {
			return err
		}

		hybridNodeIAMRole, err := iam.NewRole(ctx, "hybrid-node-iam-role", &iam.RoleArgs{
			Name:             pulumi.String("hybrid-node-iam-role"),
			AssumeRolePolicy: pulumi.String(string(eksHybridNodeTrustPolicyJSON)),
		})
		if err != nil {
			return err
		}

		// // node security group
		// nodeSG, err := ec2.NewSecurityGroup(ctx, "node-sg", &ec2.SecurityGroupArgs{
		// 	VpcId:       vpc.ID(),
		// 	Description: pulumi.String("Security group for EKS worker nodes"),
		// 	Tags: pulumi.StringMap{
		// 		"Name":        pulumi.String("eks-node-sg"),
		// 		"Environment": pulumi.String(ctx.Stack()),
		// 		"ManagedBy":   pulumi.String("pulumi"),
		// 	},
		// })
		// if err != nil {
		// 	return err
		// }

		// // allow nodes to communicate with each other
		// _, err = ec2.NewSecurityGroupRule(ctx, "node-sg-ingress-self", &ec2.SecurityGroupRuleArgs{
		// 	Type:            pulumi.String("ingress"),
		// 	FromPort:        pulumi.Int(0),
		// 	ToPort:          pulumi.Int(0),
		// 	Protocol:        pulumi.String("all"),
		// 	Self:            pulumi.Bool(true),
		// 	SecurityGroupId: nodeSG.ID(),
		// 	Description:     pulumi.String("Allow all traffic between nodes"),
		// })
		// if err != nil {
		// 	return err
		// }

		// // allow all outbound
		// _, err = ec2.NewSecurityGroupRule(ctx, "node-sg-egress-all", &ec2.SecurityGroupRuleArgs{
		// 	Type:            pulumi.String("egress"),
		// 	FromPort:        pulumi.Int(0),
		// 	ToPort:          pulumi.Int(0),
		// 	Protocol:        pulumi.String("all"),
		// 	CidrBlocks:      pulumi.StringArray{pulumi.String("0.0.0.0/0")},
		// 	SecurityGroupId: nodeSG.ID(),
		// 	Description:     pulumi.String("Allow all outbound traffic"),
		// })
		// if err != nil {
		// 	return err
		// }

		// eks cluster

		eksCluster, err := eks.NewCluster(ctx, "main-cluster", &eks.ClusterArgs{
			RoleArn:                    clusterIAMRole.Arn,
			Version:                    pulumi.String(eksVersion),
			BootstrapSelfManagedAddons: pulumi.Bool(false),
			AccessConfig: eks.ClusterAccessConfigArgs{
				AuthenticationMode:                      pulumi.String("API"),
				BootstrapClusterCreatorAdminPermissions: pulumi.Bool(true),
			},
			VpcConfig: &eks.ClusterVpcConfigArgs{
				SubnetIds: pulumi.StringArray{
					subnetOne.ID(),
					subnetTwo.ID(),
				},
			},
			RemoteNetworkConfig: &eks.ClusterRemoteNetworkConfigArgs{
				RemoteNodeNetworks: &eks.ClusterRemoteNetworkConfigRemoteNodeNetworksArgs{
					Cidrs: pulumi.StringArray{
						pulumi.String(remoteNodeNetworkCidr),
					},
				},
				RemotePodNetworks: &eks.ClusterRemoteNetworkConfigRemotePodNetworksArgs{
					Cidrs: pulumi.StringArray{
						pulumi.String(remotePodNetworkCidr),
					},
				},
			},
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("main-cluster"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		}, pulumi.DependsOn([]pulumi.Resource{
			clusterPolicyAttachment,
		}))
		if err != nil {
			return err
		}
		EKSDescribeClusterAndEKSHybridSSMPolicyJSON := eksCluster.Arn.ApplyT(func(clusterArn string) (string, error) {
			policyMap := map[string]interface{}{
				"Version": "2012-10-17",
				"Statement": []map[string]interface{}{
					{
						"Effect":   "Allow",
						"Action":   "ssm:DeregisterManagedInstance",
						"Resource": fmt.Sprintf("arn:aws:ssm:*:%s:managed-instance/*", awsAccountID),
						"Condition": map[string]map[string]string{
							"StringEquals": {
								"aws:ResourceTag/EKSClusterARN": clusterArn,
							},
						},
					},
					{
						"Effect": "Allow",
						"Action": []string{
							"ssm:DescribeInstanceInformation",
							"eks:DescribeCluster",
							"eks:ListAccessEntries",
						},
						"Resource": "*",
					},
				},
			}
			bytes, err := json.Marshal(policyMap)
			if err != nil {
				return "", err
			}
			return string(bytes), nil
		}).(pulumi.StringOutput)

		EKSDescribeClusterAndEKSHybridSSMPolicy, err := iam.NewPolicy(ctx, "eks-describe-cluster-and-hybrid-ssm-policy", &iam.PolicyArgs{
			Name:   pulumi.String("EKS-Describe-Cluster-and-Hybrid-SSM-Policy"),
			Policy: EKSDescribeClusterAndEKSHybridSSMPolicyJSON,
		})
		if err != nil {
			return err
		}

		_, err = iam.NewRolePolicyAttachment(ctx, "eks-describe-cluster-and-hybrid-ssm-policy-attachment", &iam.RolePolicyAttachmentArgs{
			PolicyArn: pulumi.Sprintf("arn:aws:iam::%s:policy/EKS-Describe-Cluster-and-Hybrid-SSM-Policy", awsAccountID),
			Role:      hybridNodeIAMRole.Name,
		}, pulumi.DependsOn([]pulumi.Resource{EKSDescribeClusterAndEKSHybridSSMPolicy}))
		if err != nil {
			return err
		}

		_, err = iam.NewRolePolicyAttachment(ctx, "amazon-ssm-managed-instance-core-attachment", &iam.RolePolicyAttachmentArgs{
			PolicyArn: pulumi.String("arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"),
			Role:      hybridNodeIAMRole.Name,
		})
		if err != nil {
			return err
		}
		_, err = iam.NewRolePolicyAttachment(ctx, "amazon-ec2-container-registry-pull-only-attachment", &iam.RolePolicyAttachmentArgs{
			PolicyArn: pulumi.String("arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryPullOnly"),
			Role:      hybridNodeIAMRole.Name,
		})
		if err != nil {
			return err
		}

		hybridNodeActivation, err := ssm.NewActivation(ctx, "hybrid-node-activation", &ssm.ActivationArgs{
			Name:        pulumi.String("hybrid-node-activation"),
			IamRole:     hybridNodeIAMRole.Name,
			Description: pulumi.String("Activation for eks hybrid gpu node"),
			Tags: pulumi.StringMap{
				"Name":          pulumi.String("hybrid-node-activation"),
				"ManagedBy":     pulumi.String("pulumi"),
				"EKSClusterARN": eksCluster.Arn,
			},
		})
		if err != nil {
			return err
		}

		tailNetAuthKey, err := tailscale.NewTailnetKey(ctx, "tailscale-authkey", &tailscale.TailnetKeyArgs{
			Reusable:      pulumi.Bool(true),
			Ephemeral:     pulumi.Bool(true),
			Preauthorized: pulumi.Bool(true),
			Expiry:        pulumi.Int(86400),
			Description:   pulumi.String("tailscale authkey for router and hybrid gpu node"),
		})
		if err != nil {
			return err
		}

		_, err = ssm.NewParameter(ctx, "hybrid-gpu-node-activation-id", &ssm.ParameterArgs{
			Name:  pulumi.String("/llm-inference/hybrid-gpu-node-activation-id"),
			Type:  ssm.ParameterTypeString,
			Value: hybridNodeActivation.ID(),
		})
		if err != nil {
			return err
		}

		_, err = ssm.NewParameter(ctx, "hybrid-gpu-node-activation-code", &ssm.ParameterArgs{
			Name:  pulumi.Sprintf("/llm-inference/hybrid-gpu-node-%s-activation-code", hybridNodeActivation.ID()),
			Type:  ssm.ParameterTypeSecureString,
			Value: hybridNodeActivation.ActivationCode,
		})
		if err != nil {
			return err
		}

		_, err = ssm.NewParameter(ctx, "tailscale-authkey", &ssm.ParameterArgs{
			Name:  pulumi.String("/llm-inference/tailscale-authkey"),
			Type:  ssm.ParameterTypeSecureString,
			Value: tailNetAuthKey.Key,
		})
		if err != nil {
			return err
		}

		vllmAPIKey, err := random.NewRandomPassword(ctx, "vllm-api-key", &random.RandomPasswordArgs{
			Length:  pulumi.Int(48),
			Special: pulumi.Bool(false),
		})
		if err != nil {
			return err
		}

		_, err = ssm.NewParameter(ctx, "vllm-api-key", &ssm.ParameterArgs{
			Name:  pulumi.String("/llm-inference/vllm-api-key"),
			Type:  ssm.ParameterTypeSecureString,
			Value: vllmAPIKey.Result,
		})
		if err != nil {
			return err
		}

		huggingfaceToken, err := requireEnv("HF_TOKEN")
		if err != nil {
			return err
		}
		dockerhubUsername, err := requireEnv("DOCKERHUB_USERNAME")
		if err != nil {
			return err
		}
		dockerhubToken, err := requireEnv("DOCKERHUB_TOKEN")
		if err != nil {
			return err
		}

		cloudflareAPIToken, err := requireEnv("CLOUDFLARE_API_TOKEN")
		if err != nil {
			return err
		}

		_, err = ssm.NewParameter(ctx, "huggingface-token", &ssm.ParameterArgs{
			Name:  pulumi.String("/llm-inference/huggingface-token"),
			Type:  ssm.ParameterTypeSecureString,
			Value: pulumi.ToSecret(pulumi.String(huggingfaceToken)).(pulumi.StringOutput),
		})
		if err != nil {
			return err
		}

		_, err = ssm.NewParameter(ctx, "dockerhub-username", &ssm.ParameterArgs{
			Name:  pulumi.String("/llm-inference/dockerhub-username"),
			Type:  ssm.ParameterTypeString,
			Value: pulumi.String(dockerhubUsername),
		})
		if err != nil {
			return err
		}

		_, err = ssm.NewParameter(ctx, "dockerhub-token", &ssm.ParameterArgs{
			Name:  pulumi.String("/llm-inference/dockerhub-token"),
			Type:  ssm.ParameterTypeSecureString,
			Value: pulumi.ToSecret(pulumi.String(dockerhubToken)).(pulumi.StringOutput),
		})
		if err != nil {
			return err
		}

		_, err = ssm.NewParameter(ctx, "cloudflare-api-token", &ssm.ParameterArgs{
			Name:  pulumi.String("/llm-inference/cloudflare-api-token"),
			Type:  ssm.ParameterTypeSecureString,
			Value: pulumi.ToSecret(pulumi.String(cloudflareAPIToken)).(pulumi.StringOutput),
		})
		if err != nil {
			return err
		}

		//eks addons - core dns
		_, err = eks.NewAddon(ctx, "eks-addon-coredns", &eks.AddonArgs{
			AddonName:   pulumi.String("coredns"),
			ClusterName: eksCluster.Name,
		})
		if err != nil {
			return err
		}

		// //eks addons - aws ebs csi driver
		// _, err = eks.NewAddon(ctx, "eks-addon-aws-ebs-csi-driver", &eks.AddonArgs{
		// 	AddonName:   pulumi.String("aws-ebs-csi-driver"),
		// 	ClusterName: eksCluster.Name,
		// })
		// if err != nil {
		// 	return err
		// }

		// eks addons - eks pod identity agent
		_, err = eks.NewAddon(ctx, "eks-addon-pod-identity-agent", &eks.AddonArgs{
			AddonName:   pulumi.String("eks-pod-identity-agent"),
			ClusterName: eksCluster.Name,
		})
		if err != nil {
			return err
		}
		// pod identity association for external secrets operator
		_, err = eks.NewPodIdentityAssociation(ctx, "eks-pod-identity-association", &eks.PodIdentityAssociationArgs{
			ClusterName:    eksCluster.Name,
			Namespace:      pulumi.String("external-secrets"),
			RoleArn:        pulumi.String(eksExternalSecretsOperatorRoleArn),
			ServiceAccount: pulumi.String("external-secrets"),
		})
		if err != nil {
			return err
		}

		// Bootstrapping Cilium before creating nodegroup.
		// once Argo CD is bootstrapped, it will be the only
		// reconciler of the Cilium.
		ciliumAPIHost := eksCluster.Endpoint.ApplyT(func(endpoint string) (string, error) {
			parsed, err := url.Parse(endpoint)
			if err != nil {
				return "", fmt.Errorf("parse EKS endpoint: %w", err)
			}
			return parsed.Hostname(), nil
		}).(pulumi.StringOutput)

		deployCilium, err := local.NewCommand(ctx, "deploy-cilium", &local.CommandArgs{
			Create: pulumi.Sprintf(`set -euo pipefail
			kubeconfig="$(mktemp)"
			trap 'rm -f "$kubeconfig"' EXIT
			aws eks update-kubeconfig --name %s --region %s --kubeconfig "$kubeconfig"
			export KUBECONFIG="$kubeconfig"
			# argo cd cilium reads the api server host from this configmap,
			kubectl create configmap cilium-k8s-service-host --namespace kube-system \
			--from-literal=host=%s --dry-run=client -o yaml | kubectl apply -f -
			# login into public ecr to increase the pull data limit
			if ! aws ecr-public get-login-password --region us-east-1 \
				| helm registry login public.ecr.aws --username AWS --password-stdin; then
				echo "warning: public ecr login failed, pulling the cilium chart anonymously" >&2
			fi
			helm upgrade --install cilium oci://public.ecr.aws/eks/cilium/cilium \
			--version %s \
			--namespace kube-system \
			--set ipam.mode=cluster-pool \
			--set ipam.operator.clusterPoolIPv4MaskSize=26 \
			--set ipam.operator.clusterPoolIPv4PodCIDRList[0]=%s \
			--set enableIPv4Masquerade=true \
			--set loadBalancer.serviceTopology=true \
			--set operator.unmanagedPodWatcher.restart=false \
			--set hubble.relay.enabled=true \
			--set hubble.ui.enabled=true \
			--set hubble.relay.image.repository=quay.io/cilium/hubble-relay \
			--set hubble.relay.image.tag=v1.20.0 \
			--set kubeProxyReplacement=true \
			--set k8sServiceHostRef.name=cilium-k8s-service-host \
			--set k8sServiceHostRef.key=host \
			--set k8sServicePort=443`, eksCluster.Name, awsRegion, ciliumAPIHost, ciliumVersion, remotePodNetworkCidr),
			Interpreter: pulumi.StringArray{
				pulumi.String("/bin/bash"),
				pulumi.String("-c"),
			},
			Triggers: pulumi.Array{eksCluster.ID()},
		}, pulumi.DependsOn([]pulumi.Resource{eksCluster}))
		if err != nil {
			return err
		}

		// // add eks access entry for current user
		// _, err = eks.NewAccessEntry(ctx, "admin-access-entry", &eks.AccessEntryArgs{
		// 	ClusterName: eksCluster.Name,
		// 	PrincipalArn: pulumi.String("arn:aws:iam::" + aws.GetCallerIdentity(ctx).Account.ApplyT(func(account string) string {
		// 		return account
		// 	}).(pulumi.StringOutput).ToStringOutput().ApplyT(func(account string) string {
		// 		fmt.Println("aws:sts:assumed-role/" + account + "/root")
		// 		return "arn:aws:iam::" + account + "/root"
		// 	}).(pulumi.StringOutput)),
		// 	AccessEntryType: pulumi.String("STANDARD"),
		// 	BootstrapConfig: &eks.AccessEntryBootstrapConfigArgs{
		// 		Groups: pulumi.StringArray{pulumi.String("system:masters")},
		// 	},
		// }, pulumi.DependsOn([]pulumi.Resource{
		// 	eksCluster,
		// }))
		// if err != nil {
		// 	return err
		// }

		// node launch template (attaches custom SG to nodes)
		nodeLaunchTemplate, err := ec2.NewLaunchTemplate(ctx, "node-launch-template", &ec2.LaunchTemplateArgs{
			Name: pulumi.String("eks-node-launch-template"),
			VpcSecurityGroupIds: pulumi.StringArray{
				// nodeSG.ID(),
				eksCluster.VpcConfig.ClusterSecurityGroupId().Elem(),
			},
			TagSpecifications: ec2.LaunchTemplateTagSpecificationArray{
				&ec2.LaunchTemplateTagSpecificationArgs{
					ResourceType: pulumi.String("instance"),
					Tags: pulumi.StringMap{
						"Name":        pulumi.String("eks-node"),
						"Environment": pulumi.String(ctx.Stack()),
						"ManagedBy":   pulumi.String("pulumi"),
					},
				},
			},
		})
		if err != nil {
			return err
		}

		// eks node group

		eksNodeGroup, err := eks.NewNodeGroup(ctx, "inference-control-plane-node-group", &eks.NodeGroupArgs{
			ClusterName:   eksCluster.Name,
			NodeGroupName: pulumi.String("inference-control-plane-node-group"),
			NodeRoleArn:   nodeRole.Arn,
			SubnetIds: pulumi.StringArray{
				subnetOne.ID(),
				subnetTwo.ID(),
			},
			InstanceTypes: pulumi.StringArray{
				pulumi.String(nodeInstanceType), //m7a.large, m6i.large, m7g.large
			},
			ScalingConfig: &eks.NodeGroupScalingConfigArgs{
				DesiredSize: pulumi.Int(1),
				MaxSize:     pulumi.Int(2),
				MinSize:     pulumi.Int(1),
			},
			UpdateConfig: &eks.NodeGroupUpdateConfigArgs{
				MaxUnavailable: pulumi.Int(1),
			},
			LaunchTemplate: &eks.NodeGroupLaunchTemplateArgs{
				Id:      nodeLaunchTemplate.ID(),
				Version: nodeLaunchTemplate.LatestVersion.ApplyT(func(v int) string { return fmt.Sprintf("%d", v) }).(pulumi.StringOutput),
			},
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("inference-control-plane-node-group"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		}, pulumi.DependsOn([]pulumi.Resource{
			workerNodePolicyAttachment,
			cnIPolicyAttachment,
			containerRegistryReadOnlyPolicyAttachment,
			deployCilium,
		}))
		if err != nil {
			return err
		}

		// // allow EKS control plane → nodes on kubelet port (required for kubectl logs/exec/port-forward)
		// _, err = ec2.NewSecurityGroupRule(ctx, "node-sg-ingress-cluster-kubelet", &ec2.SecurityGroupRuleArgs{
		// 	Type:                  pulumi.String("ingress"),
		// 	FromPort:              pulumi.Int(10250),
		// 	ToPort:                pulumi.Int(10250),
		// 	Protocol:              pulumi.String("tcp"),
		// 	SecurityGroupId:       nodeSG.ID(),
		// 	SourceSecurityGroupId: eksCluster.VpcConfig.ClusterSecurityGroupId(),
		// 	Description:           pulumi.String("Allow EKS control plane to reach kubelet on nodes"),
		// })
		// if err != nil {
		// 	return err
		// }

		// // allow EKS control plane → nodes on 443 (webhooks / admission controllers)
		// _, err = ec2.NewSecurityGroupRule(ctx, "node-sg-ingress-cluster-https", &ec2.SecurityGroupRuleArgs{
		// 	Type:                  pulumi.String("ingress"),
		// 	FromPort:              pulumi.Int(443),
		// 	ToPort:                pulumi.Int(443),
		// 	Protocol:              pulumi.String("tcp"),
		// 	SecurityGroupId:       nodeSG.ID(),
		// 	SourceSecurityGroupId: eksCluster.VpcConfig.ClusterSecurityGroupId(),
		// 	Description:           pulumi.String("Allow EKS control plane to reach nodes on 443"),
		// })
		// if err != nil {
		// 	return err
		// }

		// // allow EKS control plane → nodes on 10256 (kube-proxy health check)
		// _, err = ec2.NewSecurityGroupRule(ctx, "node-sg-ingress-cluster-kube-proxy", &ec2.SecurityGroupRuleArgs{
		// 	Type:                  pulumi.String("ingress"),
		// 	FromPort:              pulumi.Int(10256),
		// 	ToPort:                pulumi.Int(10256),
		// 	Protocol:              pulumi.String("tcp"),
		// 	SecurityGroupId:       nodeSG.ID(),
		// 	SourceSecurityGroupId: eksCluster.VpcConfig.ClusterSecurityGroupId(),
		// 	Description:           pulumi.String("Allow EKS control plane to reach kube-proxy on nodes"),
		// })
		// if err != nil {
		// 	return err
		// }

		_, err = ec2.NewSecurityGroupRule(ctx, "control-plane-node-ingress-udp-8472", &ec2.SecurityGroupRuleArgs{
			Type:            pulumi.String("ingress"),
			FromPort:        pulumi.Int(8472),
			ToPort:          pulumi.Int(8472),
			Protocol:        pulumi.String("udp"),
			CidrBlocks:      pulumi.StringArray{pulumi.String(tailscaleReservedIPRange)},
			SecurityGroupId: eksCluster.VpcConfig.ClusterSecurityGroupId().Elem(),
			Description:     pulumi.String("Allow inbound VXLAN traffic from hybrid node to aws node"),
		})
		if err != nil {
			return err
		}

		_, err = ec2.NewSecurityGroupRule(ctx, "control-plane-node-ingress-icmp-all", &ec2.SecurityGroupRuleArgs{
			Type:            pulumi.String("ingress"),
			FromPort:        pulumi.Int(-1),
			ToPort:          pulumi.Int(-1),
			Protocol:        pulumi.String("icmp"),
			CidrBlocks:      pulumi.StringArray{pulumi.String(tailscaleReservedIPRange)},
			SecurityGroupId: eksCluster.VpcConfig.ClusterSecurityGroupId().Elem(),
			Description:     pulumi.String("Allow inbound cilium health ping traffic from hybrid node to aws node"),
		})
		if err != nil {
			return err
		}

		_, err = ec2.NewSecurityGroupRule(ctx, "control-plane-node-ingress-tcp-4240", &ec2.SecurityGroupRuleArgs{
			Type:            pulumi.String("ingress"),
			FromPort:        pulumi.Int(4240),
			ToPort:          pulumi.Int(4240),
			Protocol:        pulumi.String("tcp"),
			CidrBlocks:      pulumi.StringArray{pulumi.String(tailscaleReservedIPRange)},
			SecurityGroupId: eksCluster.VpcConfig.ClusterSecurityGroupId().Elem(),
			Description:     pulumi.String("Allow inbound cilium health traffic from hybrid node to aws node"),
		})
		if err != nil {
			return err
		}

		// allowing 443 access via tialscale ip range to reach api server (nvidia node-feature-discovery worker pod)
		_, err = ec2.NewSecurityGroupRule(ctx, "control-plane-ingress-tcp-443-tailnet", &ec2.SecurityGroupRuleArgs{
			Type:            pulumi.String("ingress"),
			FromPort:        pulumi.Int(443),
			ToPort:          pulumi.Int(443),
			Protocol:        pulumi.String("tcp"),
			CidrBlocks:      pulumi.StringArray{pulumi.String(tailscaleReservedIPRange)},
			SecurityGroupId: eksCluster.VpcConfig.ClusterSecurityGroupId().Elem(),
			Description:     pulumi.String("Allow kubernetes api access from hybrid node pods masqueraded to tailscale ip"),
		})
		if err != nil {
			return err
		}

		// EKS Access Entries for IAM users

		readOnlyAccessEntry, err := eks.NewAccessEntry(ctx, "readonly-access-entry", &eks.AccessEntryArgs{
			ClusterName:  eksCluster.Name,
			PrincipalArn: pulumi.String(readOnlyUserArn),
			Type:         pulumi.String("STANDARD"),
		})
		if err != nil {
			return err
		}

		_, err = eks.NewAccessPolicyAssociation(ctx, "readonly-policy-association", &eks.AccessPolicyAssociationArgs{
			ClusterName:  eksCluster.Name,
			PolicyArn:    pulumi.String("arn:aws:eks::aws:cluster-access-policy/AmazonEKSViewPolicy"),
			PrincipalArn: readOnlyAccessEntry.PrincipalArn,
			AccessScope: &eks.AccessPolicyAssociationAccessScopeArgs{
				Type: pulumi.String("cluster"),
			},
		})
		if err != nil {
			return err
		}

		adminAccessEntry, err := eks.NewAccessEntry(ctx, "admin-access-entry", &eks.AccessEntryArgs{
			ClusterName:  eksCluster.Name,
			PrincipalArn: pulumi.String(adminUserArn),
			Type:         pulumi.String("STANDARD"),
		})
		if err != nil {
			return err
		}

		_, err = eks.NewAccessPolicyAssociation(ctx, "admin-policy-association", &eks.AccessPolicyAssociationArgs{
			ClusterName:  eksCluster.Name,
			PolicyArn:    pulumi.String("arn:aws:eks::aws:cluster-access-policy/AmazonEKSClusterAdminPolicy"),
			PrincipalArn: adminAccessEntry.PrincipalArn,
			AccessScope: &eks.AccessPolicyAssociationAccessScopeArgs{
				Type: pulumi.String("cluster"),
			},
		})
		if err != nil {
			return err
		}

		_, err = eks.NewAccessEntry(ctx, "hybrid-node-access-entry", &eks.AccessEntryArgs{
			ClusterName:  eksCluster.Name,
			PrincipalArn: hybridNodeIAMRole.Arn,
			Type:         pulumi.String("HYBRID_LINUX"),
		})
		if err != nil {
			return err
		}

		// tailscale router security group
		tailscaleRouterSG, err := ec2.NewSecurityGroup(ctx, "tailscale-router-sg", &ec2.SecurityGroupArgs{
			VpcId:       vpc.ID(),
			Description: pulumi.String("Security group for tailscale router"),
		})
		if err != nil {
			return err
		}

		// tailscalerouter's sg ingress rules
		_, err = ec2.NewSecurityGroupRule(ctx, "tailscale-router-ingress-udp-8472", &ec2.SecurityGroupRuleArgs{
			Type:            pulumi.String("ingress"),
			FromPort:        pulumi.Int(8472),
			ToPort:          pulumi.Int(8472),
			Protocol:        pulumi.String("udp"),
			CidrBlocks:      pulumi.StringArray{pulumi.String(vpcCidr)},
			SecurityGroupId: tailscaleRouterSG.ID(),
			Description:     pulumi.String("Allow inbound VXLAN traffic from aws node to hybrid node"),
		})
		if err != nil {
			return err
		}

		_, err = ec2.NewSecurityGroupRule(ctx, "tailscale-router-ingress-tcp-4240", &ec2.SecurityGroupRuleArgs{
			Type:            pulumi.String("ingress"),
			FromPort:        pulumi.Int(4240),
			ToPort:          pulumi.Int(4240),
			Protocol:        pulumi.String("tcp"),
			CidrBlocks:      pulumi.StringArray{pulumi.String(vpcCidr)},
			SecurityGroupId: tailscaleRouterSG.ID(),
			Description:     pulumi.String("Allow inbound cilium health traffic from aws node to hybrid node"),
		})
		if err != nil {
			return err
		}

		_, err = ec2.NewSecurityGroupRule(ctx, "tailscale-router-ingress-tcp-10250", &ec2.SecurityGroupRuleArgs{
			Type:            pulumi.String("ingress"),
			FromPort:        pulumi.Int(10250),
			ToPort:          pulumi.Int(10250),
			Protocol:        pulumi.String("tcp"),
			CidrBlocks:      pulumi.StringArray{pulumi.String(vpcCidr)},
			SecurityGroupId: tailscaleRouterSG.ID(),
			Description:     pulumi.String("Allow inbound kubelet traffic from aws node to hybrid node"),
		})
		if err != nil {
			return err
		}

		_, err = ec2.NewSecurityGroupRule(ctx, "tailscale-router-ingress-icmp-all", &ec2.SecurityGroupRuleArgs{
			Type:            pulumi.String("ingress"),
			FromPort:        pulumi.Int(-1),
			ToPort:          pulumi.Int(-1),
			Protocol:        pulumi.String("icmp"),
			CidrBlocks:      pulumi.StringArray{pulumi.String(vpcCidr)},
			SecurityGroupId: tailscaleRouterSG.ID(),
			Description:     pulumi.String("Allow inbound cilium health ping traffic from aws node to hybrid node"),
		})
		if err != nil {
			return err
		}

		// tailscale router sg egress rule
		_, err = ec2.NewSecurityGroupRule(ctx, "tailscale-router-sg-egress-all", &ec2.SecurityGroupRuleArgs{
			Type:            pulumi.String("egress"),
			FromPort:        pulumi.Int(0),
			ToPort:          pulumi.Int(0),
			Protocol:        pulumi.String("all"),
			CidrBlocks:      pulumi.StringArray{pulumi.String("0.0.0.0/0")},
			SecurityGroupId: tailscaleRouterSG.ID(),
			Description:     pulumi.String("Allow all outbound traffic"),
		})
		if err != nil {
			return err
		}

		scriptTemplate := string(scriptBytes)

		userData := tailNetAuthKey.Key.ToStringOutput().ApplyT(func(key string) string {
			replacer := strings.NewReplacer(
				"__TIALSCALE_AUTH_KEY__", key,
				"__ADVERTISED_ROUTES__", vpcCidr,
			)
			return replacer.Replace(scriptTemplate)
		}).(pulumi.StringOutput)

		//tailscale router instance
		tailscaleRouter, err := ec2.NewInstance(ctx, "tailscale-router", &ec2.InstanceArgs{
			Ami:          pulumi.String("resolve:ssm:/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64"),
			InstanceType: pulumi.String("t3.nano"),
			SubnetId:     subnetOne.ID(),
			VpcSecurityGroupIds: pulumi.StringArray{
				tailscaleRouterSG.ID(),
			},
			SourceDestCheck: pulumi.Bool(false),
			UserData:        userData,
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("tailscale-router"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		})
		if err != nil {
			return err
		}

		// verify the router joined the tailnet before wiring routes to it.
		// stdout is only the router's tailscale device id, which delete reads
		// back from PULUMI_COMMAND_STDOUT to remove exactly that device on destroy.
		verifyTailscaleRouter, err := local.NewCommand(ctx, "verify-tailscale-router", &local.CommandArgs{
			Create: pulumi.String(`set -euo pipefail
			: "${TAILSCALE_API_KEY:?TAILSCALE_API_KEY must be set to verify the tailscale router}"
			max_attempts=8
			delay=5
			for attempt in $(seq 1 "$max_attempts"); do
				device_id="$(curl -fsS -u "${TAILSCALE_API_KEY}:" \
					"https://api.tailscale.com/api/v2/tailnet/-/devices?fields=all" \
					| jq -r '[.devices[] | select(.hostname == "tailscale-router" and .connectedToControl == true)] | max_by(.created) | .id // empty' \
					|| true)"
				if [ -n "$device_id" ]; then
					echo "tailscale-router joined the tailnet as device ${device_id} (attempt ${attempt}/${max_attempts})" >&2
					echo "$device_id"
					exit 0
				fi
				if [ "$attempt" -lt "$max_attempts" ]; then
					echo "tailscale-router not on tailnet yet (attempt ${attempt}/${max_attempts}), retrying in ${delay}s" >&2
					sleep "$delay"
					delay=$((delay * 2))
				fi
			done
			echo "tailscale-router failed to join the tailnet after ${max_attempts} attempts" >&2
			exit 1`),
			// a failed removal only warns so it never blocks tearing down the router;
			// cleanup-stale-tailscale-router removes.
			Delete: pulumi.String(`set -euo pipefail
			: "${TAILSCALE_API_KEY:?TAILSCALE_API_KEY must be set to remove the tailscale router}"
			device_id="$(printf '%s' "${PULUMI_COMMAND_STDOUT:-}" | tr -d '[:space:]')"
			if [ -z "$device_id" ]; then
				echo "no tailscale-router device id recorded, nothing to remove" >&2
				exit 0
			fi
			status="$(curl -sS -o /dev/null -w '%{http_code}' -X DELETE -u "${TAILSCALE_API_KEY}:" \
				"https://api.tailscale.com/api/v2/device/${device_id}" || echo 000)"
			case "$status" in
				200) echo "removed tailscale-router device ${device_id} from the tailnet" >&2 ;;
				404) echo "tailscale-router device ${device_id} already removed" >&2 ;;
				*) echo "warning: removing tailscale-router device ${device_id} returned http ${status}" >&2 ;;
			esac`),
			Interpreter: pulumi.StringArray{
				pulumi.String("/bin/bash"),
				pulumi.String("-c"),
			},
			Triggers: pulumi.Array{tailscaleRouter.ID()},
		}, pulumi.DependsOn([]pulumi.Resource{tailscaleRouter}))
		if err != nil {
			return err
		}

		_, err = ec2.NewRoute(ctx, "remote-node-route", &ec2.RouteArgs{
			RouteTableId:         routeTable.ID(),
			DestinationCidrBlock: pulumi.String(remoteNodeNetworkCidr),
			NetworkInterfaceId:   tailscaleRouter.PrimaryNetworkInterfaceId,
		}, pulumi.DependsOn([]pulumi.Resource{verifyTailscaleRouter}))
		if err != nil {
			return err
		}

		_, err = ec2.NewRoute(ctx, "tailscale-reserved-range-route", &ec2.RouteArgs{
			RouteTableId:         routeTable.ID(),
			DestinationCidrBlock: pulumi.String(tailscaleReservedIPRange),
			NetworkInterfaceId:   tailscaleRouter.PrimaryNetworkInterfaceId,
		}, pulumi.DependsOn([]pulumi.Resource{verifyTailscaleRouter}))
		if err != nil {
			return err
		}

		ctx.Export("vpcId", vpc.ID())
		ctx.Export("igwId", igw.ID())
		ctx.Export("routeTableId", routeTable.ID())
		ctx.Export("vpcCidr", vpc.CidrBlock)
		ctx.Export("subnetOneId", subnetOne.ID())
		ctx.Export("subnetTwoId", subnetTwo.ID())
		ctx.Export("eksClusterId", eksCluster.ID())
		ctx.Export("eksClusterName", eksCluster.Name)
		ctx.Export("eksNodeGroupId", eksNodeGroup.ID())
		ctx.Export("awsRegion", pulumi.String(awsRegion))
		ctx.Export("eksVersion", eksCluster.Version)
		ctx.Export("remoteNodeNetworkCidr", pulumi.String(remoteNodeNetworkCidr))
		//ctx.Export("nodeSgId", nodeSG.ID())
		return nil
	})
}

func requireEnv(name string) (string, error) {
	value := os.Getenv(name)
	if value == "" {
		return "", fmt.Errorf("environment variable %s must be set", name)
	}
	return value, nil
}
