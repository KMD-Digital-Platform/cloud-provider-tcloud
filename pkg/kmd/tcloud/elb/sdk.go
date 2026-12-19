package elb

import (
	"context"
	"errors"
	"fmt"
	"time"

	golangsdk "github.com/opentelekomcloud/gophertelekomcloud"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/common/tags"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/elb/v3/listeners"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/elb/v3/loadbalancers"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/elb/v3/members"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/elb/v3/monitors"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/elb/v3/pools"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/networking/v1/eips"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

const (
	activePollInterval = 3 * time.Second
	activePollTimeout  = 5 * time.Minute
)

// Auth is the Keystone v3 credential read from cloud.conf [Global]; it is never logged.
type Auth struct {
	AuthURL, Region                   string
	Username, UserID, Password, Token string
	DomainID, DomainName              string
	TenantID, TenantName              string
}

// SDK implements API on gophertelekomcloud.
type SDK struct {
	elb *golangsdk.ServiceClient
	net *golangsdk.ServiceClient
}

var _ API = (*SDK)(nil)

// NewSDK authenticates with Keystone v3 (re-authenticating on expiry) and builds the ELB v3 and EIP clients.
func NewSDK(a Auth) (*SDK, error) {
	pc, err := openstack.AuthenticatedClient(golangsdk.AuthOptions{
		IdentityEndpoint: a.AuthURL,
		Username:         a.Username,
		UserID:           a.UserID,
		Password:         a.Password,
		TokenID:          a.Token,
		DomainID:         a.DomainID,
		DomainName:       a.DomainName,
		TenantID:         a.TenantID,
		TenantName:       a.TenantName,
		AllowReauth:      true,
	})
	if err != nil {
		return nil, fmt.Errorf("keystone authentication: %w", err)
	}
	eo := golangsdk.EndpointOpts{Region: a.Region}
	e, err := openstack.NewELBV3(pc, eo)
	if err != nil {
		return nil, fmt.Errorf("ELB v3 endpoint: %w", err)
	}
	n, err := openstack.NewNetworkV1(pc, eo)
	if err != nil {
		return nil, fmt.Errorf("EIP (network v1) endpoint: %w", err)
	}
	return &SDK{elb: e, net: n}, nil
}

func notFound(err error) bool {
	var e404 golangsdk.ErrDefault404
	var nf golangsdk.ErrResourceNotFound
	return errors.As(err, &e404) || errors.As(err, &nf)
}

func conflict(err error) bool {
	var e409 golangsdk.ErrDefault409
	return errors.As(err, &e409)
}

func retryOnConflict(ctx context.Context, what string, fn func() error) error {
	backoff := wait.Backoff{Duration: 2 * time.Second, Factor: 1.5, Steps: 6}
	return wait.ExponentialBackoffWithContext(ctx, backoff, func(context.Context) (bool, error) {
		if err := fn(); err != nil {
			if conflict(err) {
				klog.V(4).Infof("%s busy, retrying", what)
				return false, nil
			}
			return false, err
		}
		return true, nil
	})
}

func (s *SDK) waitActive(ctx context.Context, lbID string) error {
	return wait.PollUntilContextTimeout(ctx, activePollInterval, activePollTimeout, true, func(context.Context) (bool, error) {
		lb, err := loadbalancers.Get(s.elb, lbID)
		if err != nil {
			return false, err
		}
		switch lb.ProvisioningStatus {
		case "ACTIVE":
			return true, nil
		case "ERROR":
			return false, fmt.Errorf("load balancer %s is in ERROR state", lbID)
		}
		return false, nil
	})
}

// mutate runs a change on an ELB's child resource, retrying on 409, then waits for ACTIVE.
func (s *SDK) mutate(ctx context.Context, lbID string, fn func() error) error {
	if err := retryOnConflict(ctx, "load balancer "+lbID, fn); err != nil {
		return err
	}
	return s.waitActive(ctx, lbID)
}

func (s *SDK) mutateDelete(ctx context.Context, lbID string, fn func() error) error {
	err := s.mutate(ctx, lbID, func() error {
		if err := fn(); err != nil && !notFound(err) {
			return err
		}
		return nil
	})
	if notFound(err) {
		return nil
	}
	return err
}

func toLB(x *loadbalancers.LoadBalancer) LB {
	lb := LB{ID: x.ID, Name: x.Name, VipAddress: x.VipAddress, VipPortID: x.VipPortID, SubnetID: x.VipSubnetCidrID, Tags: map[string]string{}}
	for _, t := range x.Tags {
		lb.Tags[t.Key] = t.Value
	}
	for _, p := range x.PublicIps {
		if p.PublicIpID != "" {
			lb.EIPs = append(lb.EIPs, EIP{ID: p.PublicIpID, Address: p.PublicIpAddress})
		}
	}
	return lb
}

func (s *SDK) FindLoadBalancers(_ context.Context, name string) ([]LB, error) {
	items, err := loadbalancers.List(s.elb, loadbalancers.ListOpts{Name: []string{name}})
	if err != nil {
		return nil, fmt.Errorf("list load balancers: %w", err)
	}
	out := make([]LB, 0, len(items))
	for i := range items {
		out = append(out, toLB(&items[i]))
	}
	return out, nil
}

func (s *SDK) GetLoadBalancer(_ context.Context, id string) (*LB, error) {
	x, err := loadbalancers.Get(s.elb, id)
	if err != nil {
		if notFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	lb := toLB(x)
	return &lb, nil
}

func (s *SDK) CreateLoadBalancer(ctx context.Context, o CreateLBOpts) (*LB, error) {
	opts := loadbalancers.CreateOpts{
		Name:                 o.Name,
		Description:          o.Description,
		VipSubnetCidrID:      o.SubnetID,
		VpcID:                o.VpcID,
		L4Flavor:             o.L4FlavorID,
		AvailabilityZoneList: o.AvailabilityZones,
		PublicIpIDs:          o.EIPIDs,
	}
	for k, v := range o.Tags {
		opts.Tags = append(opts.Tags, tags.ResourceTag{Key: k, Value: v})
	}
	if o.NewEIPBandwidth > 0 {
		opts.PublicIp = &loadbalancers.PublicIp{
			NetworkType: "5_bgp",
			Description: o.Description,
			Bandwidth:   loadbalancers.Bandwidth{Name: cut64(o.Name), Size: o.NewEIPBandwidth, ChargeMode: "traffic", ShareType: "PER"},
		}
	}
	x, err := loadbalancers.Create(s.elb, opts)
	if err != nil {
		return nil, err
	}
	if err := s.waitActive(ctx, x.ID); err != nil {
		return nil, err
	}
	return s.GetLoadBalancer(ctx, x.ID)
}

func cut64(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}

func (s *SDK) DeleteLoadBalancer(ctx context.Context, id string) error {
	err := retryOnConflict(ctx, "load balancer "+id, func() error { return loadbalancers.Delete(s.elb, id) })
	if err != nil && !notFound(err) {
		return err
	}
	return nil
}

func (s *SDK) ListListeners(_ context.Context, lbID string) ([]Listener, error) {
	items, err := listeners.List(s.elb, listeners.ListOpts{LoadBalancerID: []string{lbID}})
	if err != nil {
		return nil, fmt.Errorf("list listeners: %w", err)
	}
	out := make([]Listener, 0, len(items))
	for _, x := range items {
		out = append(out, Listener{ID: x.ID, Name: x.Name, Protocol: x.Protocol, Port: x.ProtocolPort, PoolID: x.DefaultPoolID})
	}
	return out, nil
}

func (s *SDK) CreateListener(ctx context.Context, lbID, name, protocol string, port int) (*Listener, error) {
	var x *listeners.Listener
	err := s.mutate(ctx, lbID, func() (err error) {
		x, err = listeners.Create(s.elb, listeners.CreateOpts{LoadbalancerID: lbID, Name: name, Protocol: listeners.Protocol(protocol), ProtocolPort: port})
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Listener{ID: x.ID, Name: x.Name, Protocol: x.Protocol, Port: x.ProtocolPort}, nil
}

func (s *SDK) DeleteListener(ctx context.Context, lbID, id string) error {
	return s.mutateDelete(ctx, lbID, func() error { return listeners.Delete(s.elb, id) })
}

func (s *SDK) GetPool(_ context.Context, id string) (*Pool, error) {
	x, err := pools.Get(s.elb, id)
	if err != nil {
		if notFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &Pool{ID: x.ID, MonitorID: x.MonitorID}, nil
}

func (s *SDK) CreatePool(ctx context.Context, lbID, listenerID, name, protocol string) (*Pool, error) {
	var x *pools.Pool
	err := s.mutate(ctx, lbID, func() (err error) {
		x, err = pools.Create(s.elb, pools.CreateOpts{ListenerID: listenerID, Name: name, Protocol: protocol, LBMethod: "ROUND_ROBIN"})
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Pool{ID: x.ID, MonitorID: x.MonitorID}, nil
}

func (s *SDK) DeletePool(ctx context.Context, lbID, id string) error {
	return s.mutateDelete(ctx, lbID, func() error { return pools.Delete(s.elb, id) })
}

func (s *SDK) ListMembers(_ context.Context, poolID string) ([]Member, error) {
	items, err := members.List(s.elb, poolID, members.ListOpts{})
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	out := make([]Member, 0, len(items))
	for _, x := range items {
		out = append(out, Member{ID: x.ID, Address: x.Address, Port: x.ProtocolPort})
	}
	return out, nil
}

func (s *SDK) CreateMember(ctx context.Context, lbID, poolID, name, address, subnetID string, port int) error {
	return s.mutate(ctx, lbID, func() error {
		_, err := members.Create(s.elb, poolID, members.CreateOpts{Address: address, ProtocolPort: port, Name: name, SubnetID: subnetID})
		return err
	})
}

func (s *SDK) DeleteMember(ctx context.Context, lbID, poolID, id string) error {
	return s.mutateDelete(ctx, lbID, func() error { return members.Delete(s.elb, poolID, id) })
}

func (s *SDK) GetMonitor(_ context.Context, id string) (*Monitor, error) {
	x, err := monitors.Get(s.elb, id)
	if err != nil {
		if notFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &Monitor{ID: x.ID, MonitorOpts: MonitorOpts{
		Name: x.Name, Type: string(x.Type), Delay: x.Delay, Timeout: x.Timeout, MaxRetries: x.MaxRetries,
		Port: x.MonitorPort, URLPath: x.URLPath, HTTPMethod: x.HTTPMethod, ExpectedCodes: x.ExpectedCodes,
	}}, nil
}

func (s *SDK) CreateMonitor(ctx context.Context, lbID, poolID string, o MonitorOpts) error {
	return s.mutate(ctx, lbID, func() error {
		_, err := monitors.Create(s.elb, monitors.CreateOpts{
			PoolID: poolID, Name: o.Name, Type: monitors.Type(o.Type), Delay: o.Delay, Timeout: o.Timeout, MaxRetries: o.MaxRetries,
			MonitorPort: o.Port, URLPath: o.URLPath, HTTPMethod: o.HTTPMethod, ExpectedCodes: o.ExpectedCodes,
		})
		return err
	})
}

// UpdateMonitor changes timings and the HTTP check of a monitor of the same type; a type change is a delete and create.
func (s *SDK) UpdateMonitor(ctx context.Context, lbID, id string, o MonitorOpts) error {
	return s.mutate(ctx, lbID, func() error {
		_, err := monitors.Update(s.elb, id, monitors.UpdateOpts{
			Delay: o.Delay, Timeout: o.Timeout, MaxRetries: o.MaxRetries,
			MonitorPort: o.Port, URLPath: o.URLPath, HTTPMethod: o.HTTPMethod, ExpectedCodes: o.ExpectedCodes,
		})
		return err
	})
}

func (s *SDK) DeleteMonitor(ctx context.Context, lbID, id string) error {
	return s.mutateDelete(ctx, lbID, func() error { return monitors.Delete(s.elb, id) })
}

func (s *SDK) BindEIP(ctx context.Context, eipID, vipPortID string) error {
	return retryOnConflict(ctx, "EIP "+eipID, func() error {
		return eips.Update(s.net, eipID, eips.UpdateOpts{PortID: vipPortID}).Err
	})
}

// UnbindEIP sends an empty port_id, which the SDK's omitempty options cannot express. UNVERIFIED against T Cloud.
func (s *SDK) UnbindEIP(ctx context.Context, eipID string) error {
	return retryOnConflict(ctx, "EIP "+eipID, func() error {
		url := s.net.ServiceURL(s.net.ProjectID, "publicips", eipID)
		_, err := s.net.Put(url, map[string]interface{}{"publicip": map[string]interface{}{"port_id": ""}}, nil, &golangsdk.RequestOpts{OkCodes: []int{200}})
		if notFound(err) {
			return nil
		}
		return err
	})
}

func (s *SDK) ReleaseEIP(ctx context.Context, eipID string) error {
	err := retryOnConflict(ctx, "EIP "+eipID, func() error {
		err := eips.Delete(s.net, eipID).ExtractErr()
		var bad golangsdk.ErrDefault400
		if errors.As(err, &bad) {
			return golangsdk.ErrDefault409{} // still unbinding
		}
		return err
	})
	if err != nil && !notFound(err) {
		return err
	}
	return nil
}
