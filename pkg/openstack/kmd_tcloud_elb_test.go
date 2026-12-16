package openstack

import (
	"strings"
	"testing"
)

func TestReadConfigTCloudELB(t *testing.T) {
	cfg, err := ReadConfig(strings.NewReader(`
[Global]
auth-url = https://iam.example/v3
username = u
password = p
region = eu-de
[TCloudELB]
enabled = true
cluster-id = c1
subnet-id = sn
availability-zone = eu-de-01
availability-zone = eu-de-02
`))
	if err != nil {
		t.Fatal(err)
	}
	e := cfg.TCloudELB
	if !e.Enabled || e.ClusterID != "c1" || e.SubnetID != "sn" || len(e.AvailabilityZones) != 2 {
		t.Fatalf("unexpected [TCloudELB]: %+v", e)
	}
	if cfg.Global.Username != "u" || cfg.Global.Region != "eu-de" {
		t.Fatalf("[Global] not read: %+v", cfg.Global.Region)
	}
}
