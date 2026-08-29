package main

import (
	"encoding/json"

	"github.com/pulumi/pulumi-aws/sdk/v6/go/aws/ec2"
	"github.com/pulumi/pulumi-aws/sdk/v6/go/aws/eks"
	"github.com/pulumi/pulumi-aws/sdk/v6/go/aws/iam"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

func main() {
	pulumi.Run(func(ctx *pulumi.Context) error {
		cfg := config.New(ctx, "")
		awsCfg := config.New(ctx, "aws")
		awsRegion := awsCfg.Require("region")
		vpcCidr := cfg.Require("vpcCidr")
		subnetCidrOne := cfg.Require("subnetCidr1")
		subnetCidrTwo := cfg.Require("subnetCidr2")
		eksVersion := cfg.Require("eksVersion")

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
			Routes: ec2.RouteTableRouteArray{
				ec2.RouteTableRouteArgs{
					CidrBlock: pulumi.String("0.0.0.0/0"),
					GatewayId: pulumi.String("local"),
				},
				ec2.RouteTableRouteArgs{
					CidrBlock: pulumi.String(vpcCidr),
					GatewayId: igw.ID(),
				},
			},
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("main-route-table"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		})
		if err != nil {
			return err
		}

		subnetOne, err := ec2.NewSubnet(ctx, "main-subnet", &ec2.SubnetArgs{
			VpcId:            vpc.ID(),
			CidrBlock:        pulumi.String(subnetCidrOne),
			AvailabilityZone: pulumi.String(awsRegion + "a"),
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
			VpcId:            vpc.ID(),
			CidrBlock:        pulumi.String(subnetCidrTwo),
			AvailabilityZone: pulumi.String(awsRegion + "b"),
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("secondary-subnet"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		})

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

		workerNodePolicyAttachment, err := iam.NewRolePolicyAttachment(ctx, "example-AmazonEKSWorkerNodePolicy", &iam.RolePolicyAttachmentArgs{
			PolicyArn: pulumi.String("arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy"),
			Role:      nodeRole.Name,
		})
		if err != nil {
			return err
		}
		cnIPolicyAttachment, err := iam.NewRolePolicyAttachment(ctx, "example-AmazonEKS_CNI_Policy", &iam.RolePolicyAttachmentArgs{
			PolicyArn: pulumi.String("arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy"),
			Role:      nodeRole.Name,
		})
		if err != nil {
			return err
		}
		containerRegistryReadOnlyPolicyAttachment, err := iam.NewRolePolicyAttachment(ctx, "example-AmazonEC2ContainerRegistryReadOnly", &iam.RolePolicyAttachmentArgs{
			PolicyArn: pulumi.String("arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly"),
			Role:      nodeRole.Name,
		})
		if err != nil {
			return err
		}

		// eks cluster

		eksCluster, err := eks.NewCluster(ctx, "main-cluster", &eks.ClusterArgs{
			RoleArn: clusterIAMRole.Arn,
			Version: pulumi.String(eksVersion),
			AccessConfig: eks.ClusterAccessConfigArgs{
				AuthenticationMode: pulumi.String("API"),
			},
			VpcConfig: &eks.ClusterVpcConfigArgs{
				SubnetIds: pulumi.StringArray{
					subnetOne.ID(),
					subnetTwo.ID(),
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
		// eks node group

		eksNodeGroup, err := eks.NewNodeGroup(ctx, "main-node-group", &eks.NodeGroupArgs{
			ClusterName:   eksCluster.Name,
			NodeGroupName: pulumi.String("main-node-group"),
			NodeRoleArn:   nodeRole.Arn,
			SubnetIds: pulumi.StringArray{
				subnetOne.ID(),
				subnetTwo.ID(),
			},
			InstanceTypes: pulumi.StringArray{
				pulumi.String("t3.medium"), //m7a.large, m6i.large, m7g.large
			},
			ScalingConfig: &eks.NodeGroupScalingConfigArgs{
				DesiredSize: pulumi.Int(1),
				MaxSize:     pulumi.Int(2),
				MinSize:     pulumi.Int(1),
			},
			UpdateConfig: &eks.NodeGroupUpdateConfigArgs{
				MaxUnavailable: pulumi.Int(1),
			},
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("main-node-group"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		}, pulumi.DependsOn([]pulumi.Resource{
			workerNodePolicyAttachment,
			cnIPolicyAttachment,
			containerRegistryReadOnlyPolicyAttachment,
		}))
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
		ctx.Export("eksNodeGroupId", eksNodeGroup.ID())
		return nil
	})
}
