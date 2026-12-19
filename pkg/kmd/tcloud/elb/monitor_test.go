package elb

import (
	"sort"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"

	"k8s.io/cloud-provider-openstack/pkg/kmd/tcloud/policy"
)

func withPolicy(s *v1.Service, etp v1.ServiceExternalTrafficPolicy, hcnp int32) *v1.Service {
	s.Spec.ExternalTrafficPolicy = etp
	s.Spec.HealthCheckNodePort = hcnp
	return s
}

func labeled(n *v1.Node, kv ...string) *v1.Node {
	n.Labels = map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		n.Labels[kv[i]] = kv[i+1]
	}
	return n
}

func poolIDs(f *fakeAPI) string {
	var ids []string
	for id := range f.pools {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

func soleMonitor(t *testing.T, f *fakeAPI) (string, MonitorOpts) {
	t.Helper()
	if len(f.monitors) != 1 {
		t.Fatalf("monitors = %d, want 1: %v", len(f.monitors), f.monitors)
	}
	for id, m := range f.monitors {
		return id, m
	}
	return "", MonitorOpts{}
}

func defaultTimings(m MonitorOpts) MonitorOpts {
	m.Delay, m.Timeout, m.MaxRetries = 5, 3, 3
	return m
}

func TestMonitorFollowsTrafficPolicy(t *testing.T) {
	udp := []v1.ServicePort{{Protocol: v1.ProtocolUDP, Port: 53, NodePort: 30053}}
	cases := []struct {
		name  string
		etp   v1.ServiceExternalTrafficPolicy
		hcnp  int32
		ports []v1.ServicePort
		want  MonitorOpts
	}{
		{"Cluster: TCP on the node port", v1.ServiceExternalTrafficPolicyCluster, 0, nil,
			MonitorOpts{Type: "TCP"}},
		{"policy unset: TCP on the node port", "", 0, nil,
			MonitorOpts{Type: "TCP"}},
		{"Cluster with a leftover health check node port: still TCP", v1.ServiceExternalTrafficPolicyCluster, 31000, nil,
			MonitorOpts{Type: "TCP"}},
		{"Local: HTTP GET /healthz on the health check node port", v1.ServiceExternalTrafficPolicyLocal, 31000, nil,
			MonitorOpts{Type: "HTTP", Port: 31000, URLPath: "/healthz", HTTPMethod: "GET", ExpectedCodes: "200"}},
		{"Local without a health check node port: TCP", v1.ServiceExternalTrafficPolicyLocal, 0, nil,
			MonitorOpts{Type: "TCP"}},
		{"Local on a UDP port: UDP connect", v1.ServiceExternalTrafficPolicyLocal, 31000, udp,
			MonitorOpts{Type: "UDP_CONNECT"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			lb, _ := newLB(f)
			if _, err := lb.EnsureLoadBalancer(ctx, cluster, withPolicy(svc(nil, c.ports...), c.etp, c.hcnp), nodes); err != nil {
				t.Fatal(err)
			}
			_, got := soleMonitor(t, f)
			got.Name = ""
			if want := defaultTimings(c.want); got != want {
				t.Fatalf("monitor = %+v, want %+v", got, want)
			}
		})
	}
}

func TestSwitchingTrafficPolicyKeepsThePool(t *testing.T) {
	f := newFake()
	lb, _ := newLB(f)
	steps := []struct {
		name string
		etp  v1.ServiceExternalTrafficPolicy
		hcnp int32
		want MonitorOpts
	}{
		{"Cluster", v1.ServiceExternalTrafficPolicyCluster, 0, MonitorOpts{Type: "TCP"}},
		{"to Local", v1.ServiceExternalTrafficPolicyLocal, 31000, MonitorOpts{Type: "HTTP", Port: 31000, URLPath: "/healthz", HTTPMethod: "GET", ExpectedCodes: "200"}},
		{"back to Cluster", v1.ServiceExternalTrafficPolicyCluster, 0, MonitorOpts{Type: "TCP"}},
	}
	var pools string
	var created int
	for i, s := range steps {
		if _, err := lb.EnsureLoadBalancer(ctx, cluster, withPolicy(svc(nil), s.etp, s.hcnp), nodes); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		_, got := soleMonitor(t, f)
		got.Name = ""
		if want := defaultTimings(s.want); got != want {
			t.Fatalf("%s: monitor = %+v, want %+v", s.name, got, want)
		}
		if i == 0 {
			pools, created = poolIDs(f), f.poolsCreated
			continue
		}
		if poolIDs(f) != pools || f.poolsCreated != created {
			t.Fatalf("%s: the pool was recreated: %s (created %d), had %s (created %d)", s.name, poolIDs(f), f.poolsCreated, pools, created)
		}
		for _, p := range f.pools {
			if _, ok := f.monitors[p.MonitorID]; !ok {
				t.Fatalf("%s: pool %s points at monitor %q that does not exist", s.name, p.ID, p.MonitorID)
			}
		}
	}
}

func TestChangedHealthCheckNodePortUpdatesTheMonitorInPlace(t *testing.T) {
	f := newFake()
	lb, _ := newLB(f)
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, withPolicy(svc(nil), v1.ServiceExternalTrafficPolicyLocal, 31000), nodes); err != nil {
		t.Fatal(err)
	}
	id, _ := soleMonitor(t, f)
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, withPolicy(svc(nil), v1.ServiceExternalTrafficPolicyLocal, 32000), nodes); err != nil {
		t.Fatal(err)
	}
	gotID, got := soleMonitor(t, f)
	if gotID != id || f.monitorUpdates != 1 || f.monitorsDeleted != 0 {
		t.Fatalf("monitor %s -> %s, updates %d, deletes %d; want the same monitor updated once", id, gotID, f.monitorUpdates, f.monitorsDeleted)
	}
	if got.Port != 32000 || got.Type != "HTTP" || got.URLPath != "/healthz" {
		t.Fatalf("monitor = %+v, want HTTP /healthz on 32000", got)
	}
}

func TestUnchangedServiceChangesNothing(t *testing.T) {
	for _, etp := range []v1.ServiceExternalTrafficPolicy{v1.ServiceExternalTrafficPolicyCluster, v1.ServiceExternalTrafficPolicyLocal} {
		t.Run(string(etp), func(t *testing.T) {
			f := newFake()
			lb, _ := newLB(f)
			s := withPolicy(svc(nil), etp, 31000)
			if _, err := lb.EnsureLoadBalancer(ctx, cluster, s, nodes); err != nil {
				t.Fatal(err)
			}
			before := f.mutations
			if _, err := lb.EnsureLoadBalancer(ctx, cluster, s, nodes); err != nil {
				t.Fatal(err)
			}
			if f.mutations != before {
				t.Fatalf("a second ensure made %d changes", f.mutations-before)
			}
		})
	}
}

var selectorNodes = []*v1.Node{
	labeled(node("n1", "10.0.1.1"), "pool", "system", "zone", "a"),
	labeled(node("n2", "10.0.1.2"), "pool", "system", "zone", "b"),
	labeled(node("n3", "10.0.1.3"), "pool", "workers", "zone", "a"),
}

func TestNodeSelectorLimitsTheMembers(t *testing.T) {
	cases := []struct {
		name     string
		selector *string
		want     string
		wantErr  bool
	}{
		{"no annotation: every node", nil, "10.0.1.1,10.0.1.2,10.0.1.3", false},
		{"one label", ptr("pool=system"), "10.0.1.1,10.0.1.2", false},
		{"two labels", ptr("pool=system,zone=a"), "10.0.1.1", false},
		{"key only matches any value", ptr("zone"), "10.0.1.1,10.0.1.2,10.0.1.3", false},
		{"empty value is no selector", ptr(""), "10.0.1.1,10.0.1.2,10.0.1.3", false},
		{"matches no node", ptr("pool=missing"), "", true},
		{"malformed selector", ptr("pool in ("), "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			lb, _ := newLB(f)
			ann := map[string]string{}
			if c.selector != nil {
				ann[policy.AnnotationNodeSelector] = *c.selector
			}
			_, err := lb.EnsureLoadBalancer(ctx, cluster, svc(ann), selectorNodes)
			if c.wantErr {
				if err == nil {
					t.Fatal("want an error")
				}
				if got := memberAddrs(f); len(got) != 0 {
					t.Fatalf("a refused selector left members: %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(memberAddrs(f), ","); got != c.want {
				t.Fatalf("members = %s, want %s", got, c.want)
			}
		})
	}
}

func TestMalformedNodeSelectorIsRefusedWithAnEvent(t *testing.T) {
	f := newFake()
	lb, rec := newLB(f)
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, svc(map[string]string{policy.AnnotationNodeSelector: "pool in ("}), selectorNodes); err == nil {
		t.Fatal("want an error")
	}
	if f.mutations != 0 {
		t.Fatalf("a refused Service changed %d things", f.mutations)
	}
	select {
	case e := <-rec.Events:
		if !strings.Contains(e, "ExposureRefused") {
			t.Fatalf("event = %q, want ExposureRefused", e)
		}
	default:
		t.Fatal("no event recorded")
	}
}

func TestNodeSelectorAppliesToNodeUpdatesAndChanges(t *testing.T) {
	f := newFake()
	lb, _ := newLB(f)
	s := svc(map[string]string{policy.AnnotationNodeSelector: "pool=system"})
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, s, selectorNodes); err != nil {
		t.Fatal(err)
	}
	grown := append([]*v1.Node{
		labeled(node("n4", "10.0.1.4"), "pool", "system"),
		labeled(node("n5", "10.0.1.5"), "pool", "workers"),
	}, selectorNodes...)
	if err := lb.UpdateLoadBalancer(ctx, cluster, s, grown); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(memberAddrs(f), ","); got != "10.0.1.1,10.0.1.2,10.0.1.4" {
		t.Fatalf("members after a node update = %s, want the system nodes only", got)
	}
	s.Annotations[policy.AnnotationNodeSelector] = "pool=workers"
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, s, grown); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(memberAddrs(f), ","); got != "10.0.1.3,10.0.1.5" {
		t.Fatalf("members after the selector changed = %s, want the workers", got)
	}
}

func ptr(s string) *string { return &s }
