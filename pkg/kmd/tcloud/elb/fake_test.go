package elb

import (
	"context"
	"fmt"
	"strconv"
)

type fakeEIP struct {
	EIP
	boundTo string // VipPortID
}

type fakePool struct {
	Pool
	listenerID string
}

// fakeAPI is an in-memory ELB v3 and EIP backend.
type fakeAPI struct {
	n         int
	lbs       map[string]*LB
	listeners map[string]map[string]*Listener // lbID -> id
	pools     map[string]*fakePool
	members   map[string]map[string]*Member // poolID -> id
	monitors  map[string]MonitorOpts
	eips      map[string]*fakeEIP
	released  []string
	mutations int // counts every create/delete/bind/unbind call

	poolsCreated    int
	monitorUpdates  int
	monitorsDeleted int
	createErr       error
}

func newFake() *fakeAPI {
	return &fakeAPI{
		lbs: map[string]*LB{}, listeners: map[string]map[string]*Listener{}, pools: map[string]*fakePool{},
		members: map[string]map[string]*Member{}, monitors: map[string]MonitorOpts{}, eips: map[string]*fakeEIP{},
	}
}

func (f *fakeAPI) id(p string) string { f.n++; return p + "-" + strconv.Itoa(f.n) }

func (f *fakeAPI) addEIP(id, addr string) { f.eips[id] = &fakeEIP{EIP: EIP{ID: id, Address: addr}} }

// addForeignLB seeds an ELB, as another cluster or the API-server ELB would own it.
func (f *fakeAPI) addForeignLB(id, name string, tags map[string]string) {
	f.lbs[id] = &LB{ID: id, Name: name, VipPortID: "port-" + id, SubnetID: "subnet", Tags: tags}
	f.listeners[id] = map[string]*Listener{}
}

func (f *fakeAPI) view(id string) *LB {
	lb := *f.lbs[id]
	lb.EIPs = nil
	for _, e := range f.eips {
		if e.boundTo == lb.VipPortID {
			lb.EIPs = append(lb.EIPs, e.EIP)
		}
	}
	return &lb
}

func (f *fakeAPI) FindLoadBalancers(_ context.Context, name string) ([]LB, error) {
	var out []LB
	for id, lb := range f.lbs {
		if lb.Name == name {
			out = append(out, *f.view(id))
		}
	}
	return out, nil
}

func (f *fakeAPI) GetLoadBalancer(_ context.Context, id string) (*LB, error) {
	if _, ok := f.lbs[id]; !ok {
		return nil, ErrNotFound
	}
	return f.view(id), nil
}

func (f *fakeAPI) CreateLoadBalancer(_ context.Context, o CreateLBOpts) (*LB, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.mutations++
	id := f.id("lb")
	lb := &LB{ID: id, Name: o.Name, VipAddress: "10.0.0.50", VipPortID: "port-" + id, SubnetID: o.SubnetID, Tags: o.Tags}
	f.lbs[id] = lb
	f.listeners[id] = map[string]*Listener{}
	for _, e := range o.EIPIDs {
		f.eips[e].boundTo = lb.VipPortID
	}
	if o.NewEIPBandwidth > 0 {
		eid := f.id("eip")
		f.addEIP(eid, "203.0.113.10")
		f.eips[eid].boundTo = lb.VipPortID
	}
	return f.view(id), nil
}

func (f *fakeAPI) DeleteLoadBalancer(_ context.Context, id string) error {
	f.mutations++
	lb, ok := f.lbs[id]
	if !ok {
		return nil
	}
	for _, e := range f.eips {
		if e.boundTo == lb.VipPortID {
			e.boundTo = "" // T Cloud unbinds on LB deletion
		}
	}
	delete(f.lbs, id)
	delete(f.listeners, id)
	return nil
}

func (f *fakeAPI) ListListeners(_ context.Context, lbID string) ([]Listener, error) {
	var out []Listener
	for _, l := range f.listeners[lbID] {
		out = append(out, *l)
	}
	return out, nil
}

func (f *fakeAPI) CreateListener(_ context.Context, lbID, name, proto string, port int) (*Listener, error) {
	f.mutations++
	l := &Listener{ID: f.id("lis"), Name: name, Protocol: proto, Port: port}
	f.listeners[lbID][l.ID] = l
	return l, nil
}

func (f *fakeAPI) DeleteListener(_ context.Context, lbID, id string) error {
	f.mutations++
	delete(f.listeners[lbID], id)
	return nil
}

func (f *fakeAPI) GetPool(_ context.Context, id string) (*Pool, error) {
	p, ok := f.pools[id]
	if !ok {
		return nil, ErrNotFound
	}
	out := p.Pool
	return &out, nil
}

func (f *fakeAPI) CreatePool(_ context.Context, lbID, listenerID, _, _ string) (*Pool, error) {
	f.mutations++
	f.poolsCreated++
	p := &fakePool{Pool: Pool{ID: f.id("pool")}, listenerID: listenerID}
	f.pools[p.ID] = p
	f.members[p.ID] = map[string]*Member{}
	f.listeners[lbID][listenerID].PoolID = p.ID
	return &p.Pool, nil
}

func (f *fakeAPI) DeletePool(_ context.Context, _, id string) error {
	f.mutations++
	delete(f.pools, id)
	delete(f.members, id)
	return nil
}

func (f *fakeAPI) ListMembers(_ context.Context, poolID string) ([]Member, error) {
	var out []Member
	for _, m := range f.members[poolID] {
		out = append(out, *m)
	}
	return out, nil
}

func (f *fakeAPI) CreateMember(_ context.Context, _, poolID, _, addr, _ string, port int) error {
	f.mutations++
	m := &Member{ID: f.id("mem"), Address: addr, Port: port}
	f.members[poolID][m.ID] = m
	return nil
}

func (f *fakeAPI) DeleteMember(_ context.Context, _, poolID, id string) error {
	f.mutations++
	delete(f.members[poolID], id)
	return nil
}

func (f *fakeAPI) CreateMonitor(_ context.Context, _, poolID string, o MonitorOpts) error {
	f.mutations++
	id := f.id("mon")
	f.monitors[id] = o
	f.pools[poolID].MonitorID = id
	return nil
}

func (f *fakeAPI) GetMonitor(_ context.Context, id string) (*Monitor, error) {
	o, ok := f.monitors[id]
	if !ok {
		return nil, ErrNotFound
	}
	return &Monitor{ID: id, MonitorOpts: o}, nil
}

func (f *fakeAPI) UpdateMonitor(_ context.Context, _, id string, o MonitorOpts) error {
	f.mutations++
	f.monitorUpdates++
	if _, ok := f.monitors[id]; !ok {
		return ErrNotFound
	}
	f.monitors[id] = o
	return nil
}

func (f *fakeAPI) DeleteMonitor(_ context.Context, _, id string) error {
	f.mutations++
	f.monitorsDeleted++
	delete(f.monitors, id)
	for _, p := range f.pools {
		if p.MonitorID == id {
			p.MonitorID = ""
		}
	}
	return nil
}

func (f *fakeAPI) BindEIP(_ context.Context, eipID, vipPortID string) error {
	f.mutations++
	e, ok := f.eips[eipID]
	if !ok {
		return fmt.Errorf("eip %s: %w", eipID, ErrNotFound)
	}
	if e.boundTo != "" && e.boundTo != vipPortID {
		return fmt.Errorf("eip %s is bound to another port", eipID)
	}
	e.boundTo = vipPortID
	return nil
}

func (f *fakeAPI) UnbindEIP(_ context.Context, eipID string) error {
	f.mutations++
	if e, ok := f.eips[eipID]; ok {
		e.boundTo = ""
	}
	return nil
}

func (f *fakeAPI) ReleaseEIP(_ context.Context, eipID string) error {
	f.mutations++
	f.released = append(f.released, eipID)
	delete(f.eips, eipID)
	return nil
}
