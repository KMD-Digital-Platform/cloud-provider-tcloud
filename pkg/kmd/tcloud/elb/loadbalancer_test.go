package elb

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"k8s.io/cloud-provider-openstack/pkg/kmd/tcloud/policy"
)

const cluster = "c1"

var ctx = context.Background()

func newLB(f *fakeAPI) (*LoadBalancer, *record.FakeRecorder) {
	rec := record.NewFakeRecorder(10)
	cfg, err := Config{ClusterID: cluster, SubnetID: "subnet", AvailabilityZones: []string{"eu-de-01"}}.WithDefaults()
	if err != nil {
		panic(err)
	}
	return New(f, cfg, rec), rec
}

func svc(ann map[string]string, ports ...v1.ServicePort) *v1.Service {
	if len(ports) == 0 {
		ports = []v1.ServicePort{{Protocol: v1.ProtocolTCP, Port: 443, NodePort: 30443}}
	}
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "web", Annotations: ann},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer, Ports: ports},
	}
}

func node(name, ip string) *v1.Node {
	n := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	n.Status.Addresses = []v1.NodeAddress{{Type: v1.NodeExternalIP, Address: "198.51.100.1"}}
	if ip != "" {
		n.Status.Addresses = append(n.Status.Addresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: ip})
	}
	return n
}

var nodes = []*v1.Node{node("n1", "10.0.1.1"), node("n2", "10.0.1.2")}

var public = map[string]string{policy.AnnotationPublic: "true", policy.AnnotationPublicReason: "partners"}

func withAnn(kv ...string) map[string]string {
	m := map[string]string{}
	for k, v := range public {
		m[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func memberAddrs(f *fakeAPI) []string {
	var out []string
	for _, ms := range f.members {
		for _, m := range ms {
			out = append(out, m.Address)
		}
	}
	sort.Strings(out)
	return out
}

func onlyLB(t *testing.T, f *fakeAPI) *LB {
	t.Helper()
	if len(f.lbs) != 1 {
		t.Fatalf("want 1 ELB, have %d", len(f.lbs))
	}
	for id := range f.lbs {
		return f.view(id)
	}
	return nil
}

func TestEnsureCreate(t *testing.T) {
	cases := []struct {
		name        string
		ann         map[string]string
		seedEIP     bool
		wantEIPs    int
		wantIngress string
		wantTagEIP  bool
	}{
		{"not public: no EIP", nil, false, 0, "10.0.0.50", false},
		{"public without eip request: no EIP", public, false, 0, "10.0.0.50", false},
		{"public with new EIP", withAnn(policy.AnnotationEIPBandwidth, "10"), false, 1, "203.0.113.10", true},
		{"public with preallocated EIP", withAnn(policy.AnnotationEIPIDs, "eip-pre"), true, 1, "203.0.113.99", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			if c.seedEIP {
				f.addEIP("eip-pre", "203.0.113.99")
			}
			lb, _ := newLB(f)
			st, err := lb.EnsureLoadBalancer(ctx, cluster, svc(c.ann), nodes)
			if err != nil {
				t.Fatal(err)
			}
			got := onlyLB(t, f)
			if len(got.EIPs) != c.wantEIPs {
				t.Fatalf("EIPs = %v, want %d", got.EIPs, c.wantEIPs)
			}
			if got.Tags[policy.TagCluster] != cluster {
				t.Fatalf("ELB not tagged with the cluster: %v", got.Tags)
			}
			if (got.Tags[policy.TagEIPCreated] == "true") != c.wantTagEIP {
				t.Fatalf("eip-created tag = %q, want %v", got.Tags[policy.TagEIPCreated], c.wantTagEIP)
			}
			if len(st.Ingress) != 1 || st.Ingress[0].IP != c.wantIngress {
				t.Fatalf("ingress = %v, want %s", st.Ingress, c.wantIngress)
			}
			if a := memberAddrs(f); strings.Join(a, ",") != "10.0.1.1,10.0.1.2" {
				t.Fatalf("members = %v, want the InternalIPs", a)
			}
			if len(f.monitors) != 1 {
				t.Fatalf("monitors = %d, want 1", len(f.monitors))
			}
		})
	}
}

func TestEnsureRefusals(t *testing.T) {
	cases := []struct {
		name string
		ann  map[string]string
		want error
	}{
		{"private asks for preallocated EIP", map[string]string{policy.AnnotationEIPIDs: "eip-pre"}, policy.ErrNotPublic},
		{"private asks for new EIP", map[string]string{policy.AnnotationEIPBandwidth: "10"}, policy.ErrNotPublic},
		{"private binds existing ELB", map[string]string{policy.AnnotationELBID: "lb-x"}, policy.ErrNotPublic},
		{"public flag without classification", map[string]string{policy.AnnotationPublic: "true", policy.AnnotationEIPIDs: "e"}, policy.ErrNotPublic},
		{"public binds foreign ELB", withAnn(policy.AnnotationELBID, "lb-foreign"), policy.ErrForeignELB},
		{"public binds untagged API-server ELB", withAnn(policy.AnnotationELBID, "lb-api"), policy.ErrForeignELB},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			f.addEIP("eip-pre", "203.0.113.99")
			f.addForeignLB("lb-foreign", "other", map[string]string{policy.TagCluster: "c2"})
			f.addForeignLB("lb-api", "api-server", nil)
			lb, rec := newLB(f)
			before := f.mutations
			if _, err := lb.EnsureLoadBalancer(ctx, cluster, svc(c.ann), nodes); !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if f.mutations != before {
				t.Fatalf("a refused Service changed %d things", f.mutations-before)
			}
			if len(rec.Events) != 1 {
				t.Fatalf("want one event, got %d", len(rec.Events))
			}
		})
	}
}

func TestForeignELBWithOurNameIsNeverTouched(t *testing.T) {
	f := newFake()
	f.addForeignLB("lb-other", "kube_service_c1_ns_web", map[string]string{policy.TagCluster: "c2"})
	lb, rec := newLB(f)
	before := f.mutations

	if _, err := lb.EnsureLoadBalancer(ctx, cluster, svc(nil), nodes); !errors.Is(err, policy.ErrForeignELB) {
		t.Fatalf("ensure err = %v", err)
	}
	if err := lb.UpdateLoadBalancer(ctx, cluster, svc(nil), nodes); !errors.Is(err, policy.ErrForeignELB) {
		t.Fatalf("update err = %v", err)
	}
	if err := lb.EnsureLoadBalancerDeleted(ctx, cluster, svc(nil)); err != nil {
		t.Fatalf("delete err = %v", err)
	}
	if f.mutations != before || len(f.lbs) != 1 {
		t.Fatal("the foreign ELB was changed or deleted")
	}
	if len(rec.Events) != 2 {
		t.Fatalf("want an event per ensure and update refusal, none for delete, got %d", len(rec.Events))
	}
}

func TestDeleteRefusesForeignELBNamedByID(t *testing.T) {
	f := newFake()
	f.addForeignLB("lb-api", "api-server", nil)
	lb, _ := newLB(f)
	if err := lb.EnsureLoadBalancerDeleted(ctx, cluster, svc(withAnn(policy.AnnotationELBID, "lb-api"))); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.lbs["lb-api"]; !ok || f.mutations != 0 {
		t.Fatal("the API-server ELB was changed")
	}
}

func TestIdempotentResync(t *testing.T) {
	f := newFake()
	f.addEIP("eip-pre", "203.0.113.99")
	lb, _ := newLB(f)
	s := svc(withAnn(policy.AnnotationEIPIDs, "eip-pre"))
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, s, nodes); err != nil {
		t.Fatal(err)
	}
	after := f.mutations
	for i := 0; i < 2; i++ {
		if _, err := lb.EnsureLoadBalancer(ctx, cluster, s, nodes); err != nil {
			t.Fatal(err)
		}
	}
	if f.mutations != after {
		t.Fatalf("re-sync made %d changes", f.mutations-after)
	}
	if len(f.lbs) != 1 {
		t.Fatalf("want 1 ELB, have %d", len(f.lbs))
	}
}

func TestUpdateConvergesMembers(t *testing.T) {
	f := newFake()
	lb, _ := newLB(f)
	s := svc(nil)
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, s, nodes); err != nil {
		t.Fatal(err)
	}
	next := []*v1.Node{node("n2", "10.0.1.2"), node("n3", "10.0.1.3"), node("n4", "")}
	if err := lb.UpdateLoadBalancer(ctx, cluster, s, next); err != nil {
		t.Fatal(err)
	}
	if a := strings.Join(memberAddrs(f), ","); a != "10.0.1.2,10.0.1.3" {
		t.Fatalf("members = %s", a)
	}
	if err := lb.UpdateLoadBalancer(ctx, cluster, s, []*v1.Node{node("n4", "")}); err == nil {
		t.Fatal("want an error when no node has an InternalIP")
	}
}

func TestPortsTCPAndUDPAndStaleListener(t *testing.T) {
	f := newFake()
	lb, _ := newLB(f)
	tcp := v1.ServicePort{Protocol: v1.ProtocolTCP, Port: 53, NodePort: 30053}
	udp := v1.ServicePort{Protocol: v1.ProtocolUDP, Port: 53, NodePort: 30054}
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, svc(nil, tcp, udp), nodes); err != nil {
		t.Fatal(err)
	}
	types := map[string]bool{}
	for _, m := range f.monitors {
		types[m.Type] = true
	}
	if len(f.listeners[onlyLB(t, f).ID]) != 2 || !types["TCP"] || !types["UDP_CONNECT"] {
		t.Fatalf("want a TCP and a UDP listener with matching monitors, got %v", types)
	}
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, svc(nil, tcp), nodes); err != nil {
		t.Fatal(err)
	}
	if n := len(f.listeners[onlyLB(t, f).ID]); n != 1 || len(f.pools) != 1 || len(f.monitors) != 1 {
		t.Fatalf("stale UDP listener not removed: listeners=%d pools=%d monitors=%d", n, len(f.pools), len(f.monitors))
	}
	sctp := v1.ServicePort{Protocol: v1.ProtocolSCTP, Port: 1, NodePort: 30001}
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, svc(nil, sctp), nodes); err == nil {
		t.Fatal("want SCTP rejected")
	}
}

func TestDeleteReleasesOnlyEIPsWeCreated(t *testing.T) {
	cases := []struct {
		name         string
		ann          map[string]string
		wantReleased int
		wantPreAlive bool
	}{
		{"new EIP is released", withAnn(policy.AnnotationEIPBandwidth, "10"), 1, false},
		{"preallocated EIP is kept", withAnn(policy.AnnotationEIPIDs, "eip-pre"), 0, true},
		{"no EIP", nil, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			f.addEIP("eip-pre", "203.0.113.99")
			lb, _ := newLB(f)
			s := svc(c.ann)
			if _, err := lb.EnsureLoadBalancer(ctx, cluster, s, nodes); err != nil {
				t.Fatal(err)
			}
			if err := lb.EnsureLoadBalancerDeleted(ctx, cluster, s); err != nil {
				t.Fatal(err)
			}
			if len(f.lbs) != 0 || len(f.pools) != 0 || len(f.monitors) != 0 {
				t.Fatal("ELB and its children were not removed")
			}
			if len(f.released) != c.wantReleased {
				t.Fatalf("released = %v, want %d", f.released, c.wantReleased)
			}
			if c.wantPreAlive {
				e, ok := f.eips["eip-pre"]
				if !ok {
					t.Fatal("the pre-allocated EIP was released")
				}
				if e.boundTo != "" {
					t.Fatal("the pre-allocated EIP is still bound")
				}
			}
			if err := lb.EnsureLoadBalancerDeleted(ctx, cluster, s); err != nil {
				t.Fatalf("second delete: %v", err)
			}
		})
	}
}

func TestPublicToPrivateUnbindsEIPs(t *testing.T) {
	f := newFake()
	f.addEIP("eip-pre", "203.0.113.99")
	lb, _ := newLB(f)
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, svc(withAnn(policy.AnnotationEIPIDs, "eip-pre")), nodes); err != nil {
		t.Fatal(err)
	}
	st, err := lb.EnsureLoadBalancer(ctx, cluster, svc(nil), nodes)
	if err != nil {
		t.Fatal(err)
	}
	if len(onlyLB(t, f).EIPs) != 0 || st.Ingress[0].IP != "10.0.0.50" {
		t.Fatal("EIP still bound after the declaration was removed")
	}
	if _, ok := f.eips["eip-pre"]; !ok || len(f.released) != 0 {
		t.Fatal("a pre-allocated EIP must be unbound, never released")
	}
}

func TestBindOwnedExistingELB(t *testing.T) {
	f := newFake()
	f.addForeignLB("lb-mine", "shared", map[string]string{policy.TagCluster: cluster})
	f.addEIP("eip-pre", "203.0.113.99")
	lb, _ := newLB(f)
	st, err := lb.EnsureLoadBalancer(ctx, cluster, svc(withAnn(policy.AnnotationELBID, "lb-mine", policy.AnnotationEIPIDs, "eip-pre")), nodes)
	if err != nil {
		t.Fatal(err)
	}
	if st.Ingress[0].IP != "203.0.113.99" || len(f.lbs) != 1 {
		t.Fatalf("status %v, ELBs %d", st.Ingress, len(f.lbs))
	}
	if err := lb.EnsureLoadBalancerDeleted(ctx, cluster, svc(withAnn(policy.AnnotationELBID, "lb-mine"))); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.lbs["lb-mine"]; !ok {
		t.Fatal("a bound existing ELB must be kept on Service deletion")
	}
}

func TestNewEIPOnExistingELBIsRefused(t *testing.T) {
	f := newFake()
	lb, _ := newLB(f)
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, svc(nil), nodes); err != nil {
		t.Fatal(err)
	}
	if _, err := lb.EnsureLoadBalancer(ctx, cluster, svc(withAnn(policy.AnnotationEIPBandwidth, "10")), nodes); err == nil {
		t.Fatal("want an error: a new EIP is only created with the ELB")
	}
}

func TestConfigRequiresClusterIdentity(t *testing.T) {
	for _, c := range []Config{
		{SubnetID: "s", AvailabilityZones: []string{"a"}},
		{ClusterID: "c", AvailabilityZones: []string{"a"}},
		{ClusterID: "c", SubnetID: "s"},
	} {
		if _, err := c.WithDefaults(); err == nil {
			t.Fatalf("%+v must be rejected", c)
		}
	}
}

func TestGetAndDeleteTreatNotOursAsAbsent(t *testing.T) {
	tests := []struct {
		name string
		tags map[string]string
	}{
		{"foreign-tagged ELB", map[string]string{policy.TagCluster: "c2"}},
		{"untagged ELB", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.addForeignLB("lb-x", "x", tc.tags)
			lb, rec := newLB(f)
			s := svc(withAnn(policy.AnnotationELBID, "lb-x"))
			st, exists, err := lb.GetLoadBalancer(ctx, cluster, s)
			if err != nil || exists || st != nil {
				t.Fatalf("GetLoadBalancer = %v, %v, %v; want nil, false, nil", st, exists, err)
			}
			if err := lb.EnsureLoadBalancerDeleted(ctx, cluster, s); err != nil {
				t.Fatal(err)
			}
			if _, ok := f.lbs["lb-x"]; !ok || f.mutations != 0 {
				t.Fatalf("the ELB was changed (mutations=%d)", f.mutations)
			}
			if len(rec.Events) != 0 {
				t.Fatalf("delete path must not emit refusal events, got %d", len(rec.Events))
			}
			if _, err := lb.EnsureLoadBalancer(ctx, cluster, s, nodes); !errors.Is(err, policy.ErrForeignELB) {
				t.Fatalf("ensure must still refuse, got %v", err)
			}
		})
	}
}

func TestGetAndDeleteMissingNamedELBAndBadAnnotations(t *testing.T) {
	f := newFake()
	lb, _ := newLB(f)
	for _, s := range []*v1.Service{svc(withAnn(policy.AnnotationELBID, "gone")), svc(map[string]string{policy.AnnotationELBID: "gone"})} {
		if _, exists, err := lb.GetLoadBalancer(ctx, cluster, s); err != nil || exists {
			t.Fatalf("Get = %v, %v", exists, err)
		}
		if err := lb.EnsureLoadBalancerDeleted(ctx, cluster, s); err != nil {
			t.Fatal(err)
		}
	}
}
