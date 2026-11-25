// pulumi config set gpuNodePublicIP <ip>
package main

import (
	"fmt"
	"net/netip"

	"github.com/pulumi/pulumi-cloudflare/sdk/v6/go/cloudflare"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

func main() {
	pulumi.Run(func(ctx *pulumi.Context) error {
		cfg := config.New(ctx, "")
		zoneName := cfg.Require("cloudflareZone")
		hostname := cfg.Require("hostname")
		gpuNodePublicIP := cfg.Require("gpuNodePublicIP")

		address, err := netip.ParseAddr(gpuNodePublicIP)
		if err != nil || !address.Is4() {
			return fmt.Errorf("gpuNodePublicIP %q is not an ipv4 address", gpuNodePublicIP)
		}

		zone := cloudflare.LookupZoneOutput(ctx, cloudflare.LookupZoneOutputArgs{
			Filter: cloudflare.GetZoneFilterArgs{
				Name:  pulumi.String(zoneName),
				Match: pulumi.String("all"),
			},
		})

		record, err := cloudflare.NewDnsRecord(ctx, "gateway", &cloudflare.DnsRecordArgs{
			ZoneId:  zone.Id(),
			Name:    pulumi.String(hostname),
			Type:    pulumi.String("A"),
			Content: pulumi.String(address.String()),
			Ttl:     pulumi.Float64(60),
			Proxied: pulumi.Bool(false),
			Comment: pulumi.Sprintf("hybrid gpu node gateway, pulumi stack %s", ctx.Stack()),
		})
		if err != nil {
			return err
		}

		ctx.Export("hostname", record.Name)
		ctx.Export("gpuNodePublicIP", record.Content)
		return nil
	})
}
