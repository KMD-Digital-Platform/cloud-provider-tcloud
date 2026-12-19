package elb

import (
	"context"
	"errors"
	"fmt"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/record"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/klog/v2"

	"k8s.io/cloud-provider-openstack/pkg/kmd/tcloud/policy"
)

const (
	lbNamePrefix = "kube_service"
	maxNameLen   = 255
)

// Config is the [TCloudELB] section of cloud.conf.
type Config struct {
	Enabled           bool     `gcfg:"enabled"`
	ClusterID         string   `gcfg:"cluster-id"`
	SubnetID          string   `gcfg:"subnet-id"`
	VpcID             string   `gcfg:"vpc-id"`
	AvailabilityZones []string `gcfg:"availability-zone"`
	L4FlavorID        string   `gcfg:"l4-flavor-id"`
	MonitorDelay      int      `gcfg:"monitor-delay"`
	MonitorTimeout    int      `gcfg:"monitor-timeout"`
	MonitorMaxRetries int      `gcfg:"monitor-max-retries"`
}

// WithDefaults fills the monitor settings and validates the required ones.
func (c Config) WithDefaults() (Config, error) {
	if c.ClusterID == "" {
		return c, errors.New("[TCloudELB] cluster-id is required: it is the ownership tag of every ELB")
	}
	if c.SubnetID == "" {
		return c, errors.New("[TCloudELB] subnet-id is required")
	}
	if len(c.AvailabilityZones) == 0 {
		return c, errors.New("[TCloudELB] availability-zone is required")
	}
	if c.MonitorDelay == 0 {
		c.MonitorDelay = 5
	}
	if c.MonitorTimeout == 0 {
		c.MonitorTimeout = 3
	}
	if c.MonitorMaxRetries == 0 {
		c.MonitorMaxRetries = 3
	}
	return c, nil
}

// LoadBalancer serves LoadBalancer Services on dedicated ELB v3.
type LoadBalancer struct {
	api      API
	cfg      Config
	recorder record.EventRecorder
}

var _ cloudprovider.LoadBalancer = (*LoadBalancer)(nil)

func New(api API, cfg Config, recorder record.EventRecorder) *LoadBalancer {
	return &LoadBalancer{api: api, cfg: cfg, recorder: recorder}
}

func (l *LoadBalancer) GetLoadBalancerName(_ context.Context, _ string, svc *v1.Service) string {
	return l.name(svc)
}

func (l *LoadBalancer) name(svc *v1.Service) string {
	n := fmt.Sprintf("%s_%s_%s_%s", lbNamePrefix, l.cfg.ClusterID, svc.Namespace, svc.Name)
	if len(n) > maxNameLen {
		n = n[:maxNameLen]
	}
	return n
}

func (l *LoadBalancer) refuse(svc *v1.Service, reason string, err error) error {
	klog.Warningf("service %s/%s refused: %v", svc.Namespace, svc.Name, err)
	if l.recorder != nil {
		l.recorder.Event(svc, v1.EventTypeWarning, reason, err.Error())
	}
	return err
}

// find returns the ELB of the Service: the named existing one, or the one by name. Foreign ELBs are refused.
func (l *LoadBalancer) find(ctx context.Context, svc *v1.Service, exp policy.Exposure) (*LB, error) {
	lb, err := l.lookup(ctx, svc, exp)
	if err != nil {
		return nil, err
	}
	if lb == nil && exp.ELBID != "" {
		return nil, fmt.Errorf("load balancer %q named by %s not found", exp.ELBID, policy.AnnotationELBID)
	}
	if lb == nil {
		return nil, nil
	}
	if err := policy.CheckOwnership(lb.Tags, l.cfg.ClusterID); err != nil {
		return nil, l.refuse(svc, "ForeignLoadBalancer", fmt.Errorf("load balancer %s (%s): %w", lb.Name, lb.ID, err))
	}
	return lb, nil
}

// findOwned is find for the read and delete paths: an ELB that is missing or not ours is "does not exist for this Service", with no event.
func (l *LoadBalancer) findOwned(ctx context.Context, svc *v1.Service) (*LB, error) {
	exp, _ := policy.ParseExposure(svc.Annotations)
	lb, err := l.lookup(ctx, svc, exp)
	if err != nil || lb == nil {
		return nil, err
	}
	if policy.CheckOwnership(lb.Tags, l.cfg.ClusterID) != nil {
		klog.Infof("service %s/%s: load balancer %s is not owned by this cluster, treated as absent", svc.Namespace, svc.Name, lb.ID)
		return nil, nil
	}
	return lb, nil
}

func (l *LoadBalancer) lookup(ctx context.Context, svc *v1.Service, exp policy.Exposure) (*LB, error) {
	var lb *LB
	if exp.ELBID != "" {
		got, err := l.api.GetLoadBalancer(ctx, exp.ELBID)
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		lb = got
	} else {
		name := l.name(svc)
		items, err := l.api.FindLoadBalancers(ctx, name)
		if err != nil {
			return nil, err
		}
		for i := range items {
			if items[i].Name == name {
				lb = &items[i]
				break
			}
		}
	}
	return lb, nil
}

func (l *LoadBalancer) GetLoadBalancer(ctx context.Context, _ string, svc *v1.Service) (*v1.LoadBalancerStatus, bool, error) {
	lb, err := l.findOwned(ctx, svc)
	if err != nil || lb == nil {
		return nil, false, err
	}
	return status(lb), true, nil
}

func (l *LoadBalancer) EnsureLoadBalancer(ctx context.Context, _ string, svc *v1.Service, nodes []*v1.Node) (*v1.LoadBalancerStatus, error) {
	if len(svc.Spec.Ports) == 0 {
		return nil, fmt.Errorf("no ports on service %s/%s", svc.Namespace, svc.Name)
	}
	for _, p := range svc.Spec.Ports {
		if p.Protocol != v1.ProtocolTCP && p.Protocol != v1.ProtocolUDP {
			return nil, fmt.Errorf("protocol %s of port %d is not supported (TCP and UDP only)", p.Protocol, p.Port)
		}
	}
	exp, err := policy.ParseExposure(svc.Annotations)
	if err != nil {
		return nil, l.refuse(svc, "ExposureRefused", err)
	}
	nodes, err = selectNodes(svc, exp, nodes)
	if err != nil {
		return nil, err
	}
	lb, err := l.find(ctx, svc, exp)
	if err != nil {
		return nil, err
	}
	if lb == nil {
		if lb, err = l.create(ctx, svc, exp); err != nil {
			return nil, err
		}
	}
	if err := l.reconcileEIPs(ctx, lb, exp); err != nil {
		return nil, err
	}
	if err := l.reconcileListeners(ctx, lb, svc, nodes); err != nil {
		return nil, err
	}
	lb, err = l.api.GetLoadBalancer(ctx, lb.ID)
	if err != nil {
		return nil, err
	}
	return status(lb), nil
}

func (l *LoadBalancer) create(ctx context.Context, svc *v1.Service, exp policy.Exposure) (*LB, error) {
	tags := map[string]string{policy.TagCluster: l.cfg.ClusterID}
	if exp.NewEIPBandwidth > 0 {
		tags[policy.TagEIPCreated] = "true"
	}
	lb, err := l.api.CreateLoadBalancer(ctx, CreateLBOpts{
		Name:              l.name(svc),
		Description:       fmt.Sprintf("Kubernetes service %s/%s", svc.Namespace, svc.Name),
		SubnetID:          l.cfg.SubnetID,
		VpcID:             l.cfg.VpcID,
		L4FlavorID:        l.cfg.L4FlavorID,
		AvailabilityZones: l.cfg.AvailabilityZones,
		Tags:              tags,
		EIPIDs:            exp.EIPIDs,
		NewEIPBandwidth:   exp.NewEIPBandwidth,
	})
	if err != nil {
		return nil, fmt.Errorf("create load balancer: %w", err)
	}
	klog.V(2).Infof("created load balancer %s (%s) for service %s/%s", lb.Name, lb.ID, svc.Namespace, svc.Name)
	return lb, nil
}

// reconcileEIPs binds the named pre-allocated EIPs of a public Service and unbinds every EIP of any other Service.
func (l *LoadBalancer) reconcileEIPs(ctx context.Context, lb *LB, exp policy.Exposure) error {
	have := map[string]bool{}
	for _, e := range lb.EIPs {
		have[e.ID] = true
	}
	if !exp.Public {
		for _, e := range lb.EIPs {
			if err := l.dropEIP(ctx, lb, e.ID); err != nil {
				return err
			}
		}
		return nil
	}
	for _, id := range exp.EIPIDs {
		if have[id] {
			continue
		}
		if err := l.api.BindEIP(ctx, id, lb.VipPortID); err != nil {
			return fmt.Errorf("bind EIP %s: %w", id, err)
		}
	}
	if exp.NewEIPBandwidth > 0 && len(lb.EIPs) == 0 && lb.Tags[policy.TagEIPCreated] != "true" {
		return fmt.Errorf("a new EIP can only be requested when the load balancer is created; use %s", policy.AnnotationEIPIDs)
	}
	return nil
}

func (l *LoadBalancer) dropEIP(ctx context.Context, lb *LB, eipID string) error {
	if err := l.api.UnbindEIP(ctx, eipID); err != nil {
		return fmt.Errorf("unbind EIP %s: %w", eipID, err)
	}
	if lb.Tags[policy.TagEIPCreated] == "true" {
		if err := l.api.ReleaseEIP(ctx, eipID); err != nil {
			return fmt.Errorf("release EIP %s: %w", eipID, err)
		}
	}
	return nil
}

func portKey(proto string, port int) string { return fmt.Sprintf("%s/%d", proto, port) }

func (l *LoadBalancer) reconcileListeners(ctx context.Context, lb *LB, svc *v1.Service, nodes []*v1.Node) error {
	existing, err := l.api.ListListeners(ctx, lb.ID)
	if err != nil {
		return err
	}
	byKey := map[string]Listener{}
	for _, x := range existing {
		byKey[portKey(x.Protocol, x.Port)] = x
	}
	prefix := l.name(svc) + "_"
	wanted := map[string]bool{}
	for _, p := range svc.Spec.Ports {
		key := portKey(string(p.Protocol), int(p.Port))
		wanted[key] = true
		lis, ok := byKey[key]
		if !ok {
			created, err := l.api.CreateListener(ctx, lb.ID, cut(fmt.Sprintf("%s%s_%d", prefix, p.Protocol, p.Port)), string(p.Protocol), int(p.Port))
			if err != nil {
				return fmt.Errorf("create listener %s: %w", key, err)
			}
			lis = *created
		}
		pool, err := l.ensurePool(ctx, lb, lis, svc, p)
		if err != nil {
			return err
		}
		if err := l.reconcileMembers(ctx, lb, pool.ID, int(p.NodePort), nodes); err != nil {
			return err
		}
		if err := l.reconcileMonitor(ctx, lb.ID, pool, l.wantMonitor(svc, p, prefix)); err != nil {
			return fmt.Errorf("monitor for %s: %w", key, err)
		}
	}
	for _, x := range existing {
		if strings.HasPrefix(x.Name, prefix) && !wanted[portKey(x.Protocol, x.Port)] {
			if err := l.deleteListener(ctx, lb.ID, x); err != nil {
				return err
			}
		}
	}
	return nil
}

// wantMonitor is TCP on the node port (UDP connect for UDP); a Local TCP Service with a health check node port gets HTTP GET /healthz on it.
func (l *LoadBalancer) wantMonitor(svc *v1.Service, p v1.ServicePort, prefix string) MonitorOpts {
	m := MonitorOpts{
		Name: cut(fmt.Sprintf("%s%s_%d", prefix, p.Protocol, p.Port)), Type: "TCP",
		Delay: l.cfg.MonitorDelay, Timeout: l.cfg.MonitorTimeout, MaxRetries: l.cfg.MonitorMaxRetries,
	}
	switch {
	case p.Protocol == v1.ProtocolUDP:
		m.Type = "UDP_CONNECT"
	case svc.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyLocal && svc.Spec.HealthCheckNodePort > 0:
		m.Type, m.Port = "HTTP", int(svc.Spec.HealthCheckNodePort)
		m.URLPath, m.HTTPMethod, m.ExpectedCodes = "/healthz", "GET", "200"
	}
	return m
}

func sameMonitor(have, want MonitorOpts) bool {
	if have.Delay != want.Delay || have.Timeout != want.Timeout || have.MaxRetries != want.MaxRetries {
		return false
	}
	if want.Type != "HTTP" {
		return true
	}
	return have.Port == want.Port && have.URLPath == want.URLPath && have.HTTPMethod == want.HTTPMethod && have.ExpectedCodes == want.ExpectedCodes
}

// reconcileMonitor creates the monitor, updates it in place, or replaces it when its type changes; the pool is never touched.
func (l *LoadBalancer) reconcileMonitor(ctx context.Context, lbID string, pool *Pool, want MonitorOpts) error {
	if pool.MonitorID == "" {
		return l.api.CreateMonitor(ctx, lbID, pool.ID, want)
	}
	have, err := l.api.GetMonitor(ctx, pool.MonitorID)
	if errors.Is(err, ErrNotFound) {
		return l.api.CreateMonitor(ctx, lbID, pool.ID, want)
	}
	if err != nil {
		return err
	}
	if have.Type != want.Type {
		if err := l.api.DeleteMonitor(ctx, lbID, have.ID); err != nil {
			return err
		}
		return l.api.CreateMonitor(ctx, lbID, pool.ID, want)
	}
	if sameMonitor(have.MonitorOpts, want) {
		return nil
	}
	return l.api.UpdateMonitor(ctx, lbID, have.ID, want)
}

// selectNodes keeps the nodes the Service's node selector matches; matching none is an error.
func selectNodes(svc *v1.Service, exp policy.Exposure, nodes []*v1.Node) ([]*v1.Node, error) {
	if exp.NodeSelector == nil || exp.NodeSelector.Empty() {
		return nodes, nil
	}
	out := make([]*v1.Node, 0, len(nodes))
	for _, n := range nodes {
		if exp.NodeSelector.Matches(labels.Set(n.Labels)) {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no node matches %s=%q of service %s/%s", policy.AnnotationNodeSelector, exp.NodeSelector.String(), svc.Namespace, svc.Name)
	}
	return out, nil
}

func (l *LoadBalancer) ensurePool(ctx context.Context, lb *LB, lis Listener, svc *v1.Service, p v1.ServicePort) (*Pool, error) {
	if lis.PoolID != "" {
		pool, err := l.api.GetPool(ctx, lis.PoolID)
		if err == nil {
			return pool, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	pool, err := l.api.CreatePool(ctx, lb.ID, lis.ID, cut(fmt.Sprintf("%s_%s_%d", l.name(svc), p.Protocol, p.Port)), string(p.Protocol))
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	return pool, nil
}

func internalIP(n *v1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == v1.NodeInternalIP && a.Address != "" {
			return a.Address
		}
	}
	return ""
}

func (l *LoadBalancer) reconcileMembers(ctx context.Context, lb *LB, poolID string, nodePort int, nodes []*v1.Node) error {
	if nodePort == 0 {
		return fmt.Errorf("service has no NodePort; cannot add members to pool %s", poolID)
	}
	wanted := map[string]string{} // address -> node name
	for _, n := range nodes {
		if ip := internalIP(n); ip != "" {
			wanted[ip] = n.Name
		} else {
			klog.Warningf("skipping node %s: no InternalIP", n.Name)
		}
	}
	if len(wanted) == 0 {
		return fmt.Errorf("no node with an InternalIP for pool %s", poolID)
	}
	existing, err := l.api.ListMembers(ctx, poolID)
	if err != nil {
		return err
	}
	have := map[string]string{}
	for _, m := range existing {
		if m.Port == nodePort {
			have[m.Address] = m.ID
		} else if err := l.api.DeleteMember(ctx, lb.ID, poolID, m.ID); err != nil {
			return fmt.Errorf("remove member %s: %w", m.Address, err)
		}
	}
	for addr, name := range wanted {
		if _, ok := have[addr]; ok {
			continue
		}
		if err := l.api.CreateMember(ctx, lb.ID, poolID, cut(name), addr, lb.SubnetID, nodePort); err != nil {
			return fmt.Errorf("add member %s: %w", addr, err)
		}
	}
	for addr, id := range have {
		if _, ok := wanted[addr]; !ok {
			if err := l.api.DeleteMember(ctx, lb.ID, poolID, id); err != nil {
				return fmt.Errorf("remove member %s: %w", addr, err)
			}
		}
	}
	return nil
}

func (l *LoadBalancer) UpdateLoadBalancer(ctx context.Context, _ string, svc *v1.Service, nodes []*v1.Node) error {
	exp, err := policy.ParseExposure(svc.Annotations)
	if err != nil {
		return l.refuse(svc, "ExposureRefused", err)
	}
	nodes, err = selectNodes(svc, exp, nodes)
	if err != nil {
		return err
	}
	lb, err := l.find(ctx, svc, exp)
	if err != nil {
		return err
	}
	if lb == nil {
		return fmt.Errorf("load balancer for service %s/%s not found", svc.Namespace, svc.Name)
	}
	listeners, err := l.api.ListListeners(ctx, lb.ID)
	if err != nil {
		return err
	}
	byKey := map[string]Listener{}
	for _, x := range listeners {
		byKey[portKey(x.Protocol, x.Port)] = x
	}
	for _, p := range svc.Spec.Ports {
		lis, ok := byKey[portKey(string(p.Protocol), int(p.Port))]
		if !ok || lis.PoolID == "" {
			return fmt.Errorf("listener or pool for port %s/%d of service %s/%s not found", p.Protocol, p.Port, svc.Namespace, svc.Name)
		}
		if err := l.reconcileMembers(ctx, lb, lis.PoolID, int(p.NodePort), nodes); err != nil {
			return err
		}
	}
	return nil
}

// EnsureLoadBalancerDeleted removes what the Service owns. A foreign ELB is left untouched, and an ELB bound by ID is kept.
func (l *LoadBalancer) EnsureLoadBalancerDeleted(ctx context.Context, _ string, svc *v1.Service) error {
	exp, _ := policy.ParseExposure(svc.Annotations)
	lb, err := l.findOwned(ctx, svc)
	if err != nil {
		return err
	}
	if lb == nil {
		return nil
	}
	listeners, err := l.api.ListListeners(ctx, lb.ID)
	if err != nil {
		return err
	}
	prefix := l.name(svc) + "_"
	shared := exp.ELBID != ""
	for _, x := range listeners {
		if shared && !strings.HasPrefix(x.Name, prefix) {
			continue
		}
		if err := l.deleteListener(ctx, lb.ID, x); err != nil {
			return err
		}
	}
	if shared {
		return nil
	}
	if err := l.api.DeleteLoadBalancer(ctx, lb.ID); err != nil {
		return fmt.Errorf("delete load balancer %s: %w", lb.ID, err)
	}
	if lb.Tags[policy.TagEIPCreated] == "true" {
		for _, e := range lb.EIPs {
			if err := l.api.ReleaseEIP(ctx, e.ID); err != nil {
				return fmt.Errorf("release EIP %s: %w", e.ID, err)
			}
		}
	}
	return nil
}

func (l *LoadBalancer) deleteListener(ctx context.Context, lbID string, lis Listener) error {
	if lis.PoolID != "" {
		pool, err := l.api.GetPool(ctx, lis.PoolID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if pool != nil {
			if pool.MonitorID != "" {
				if err := l.api.DeleteMonitor(ctx, lbID, pool.MonitorID); err != nil {
					return err
				}
			}
			members, err := l.api.ListMembers(ctx, pool.ID)
			if err != nil {
				return err
			}
			for _, m := range members {
				if err := l.api.DeleteMember(ctx, lbID, pool.ID, m.ID); err != nil {
					return err
				}
			}
			if err := l.api.DeletePool(ctx, lbID, pool.ID); err != nil {
				return err
			}
		}
	}
	return l.api.DeleteListener(ctx, lbID, lis.ID)
}

func status(lb *LB) *v1.LoadBalancerStatus {
	s := &v1.LoadBalancerStatus{}
	for _, e := range lb.EIPs {
		if e.Address != "" {
			s.Ingress = append(s.Ingress, v1.LoadBalancerIngress{IP: e.Address})
		}
	}
	if len(s.Ingress) == 0 && lb.VipAddress != "" {
		s.Ingress = append(s.Ingress, v1.LoadBalancerIngress{IP: lb.VipAddress})
	}
	return s
}

func cut(s string) string {
	if len(s) > maxNameLen {
		return s[:maxNameLen]
	}
	return s
}
