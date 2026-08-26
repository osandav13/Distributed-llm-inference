package main

import (
	"github.com/pulumi/pulumi-aws/sdk/v6/go/aws/ec2"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

func main() {
	pulumi.Run(func(ctx *pulumi.Context) error {
		cfg := config.New(ctx, "")
		vpcCidr := cfg.Require("vpcCidr")
		subnetCidrOne := cfg.Require("subnetCidr1")
		subnetCidrTwo := cfg.Require("subnetCidr2")
		//eksVersion := cfg.Require("eksVersion")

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

		subnetOne, err := ec2.NewSubnet(ctx, "main-subnet", &ec2.SubnetArgs{
			VpcId:     vpc.ID(),
			CidrBlock: pulumi.String(subnetCidrOne),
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
			VpcId:     vpc.ID(),
			CidrBlock: pulumi.String(subnetCidrTwo),
			Tags: pulumi.StringMap{
				"Name":        pulumi.String("secondary-subnet"),
				"Environment": pulumi.String(ctx.Stack()),
				"ManagedBy":   pulumi.String("pulumi"),
			},
		})

		if err != nil {
			return err
		}

		ctx.Export("vpcId", vpc.ID())
		ctx.Export("vpcCidr", vpc.CidrBlock)
		ctx.Export("subnetOneId", subnetOne.ID())
		ctx.Export("subnetTwoId", subnetTwo.ID())

		return nil
	})
}
