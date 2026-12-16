package openstack

import (
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/klog/v2"

	"k8s.io/cloud-provider-openstack/pkg/client"
	tcloudelb "k8s.io/cloud-provider-openstack/pkg/kmd/tcloud/elb"
)

type kmdTCloudOpts struct {
	elb  tcloudelb.Config
	auth client.AuthOpts
}

// tcloudLoadBalancer serves LoadBalancer Services on T Cloud ELB v3 instead of Octavia.
func (os *OpenStack) tcloudLoadBalancer() (cloudprovider.LoadBalancer, bool) {
	cfg, err := os.kmdOpts.elb.WithDefaults()
	if err != nil {
		klog.Fatalf("Config error: %v", err)
		return nil, false
	}
	a := os.kmdOpts.auth
	api, err := tcloudelb.NewSDK(tcloudelb.Auth{
		AuthURL: a.AuthURL, Region: a.Region,
		Username: a.Username, UserID: a.UserID, Password: a.Password, Token: a.Token,
		DomainID: firstNonEmpty(a.UserDomainID, a.DomainID), DomainName: firstNonEmpty(a.UserDomainName, a.DomainName),
		TenantID: a.TenantID, TenantName: a.TenantName,
	})
	if err != nil {
		klog.Fatalf("Failed to create the T Cloud ELB v3 client: %v", err)
		return nil, false
	}
	klog.V(1).Infof("Claiming to support LoadBalancer on T Cloud ELB v3 for cluster %q", cfg.ClusterID)
	return tcloudelb.New(api, cfg, os.eventRecorder), true
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
