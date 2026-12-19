// Package elb implements cloudprovider.LoadBalancer on T Cloud's dedicated ELB v3 API.
// Reconciliation logic adapted from github.com/opentelekomcloud/cloud-provider-opentelekomcloud v0.1.0 (Apache-2.0).
package elb

import (
	"context"
	"errors"
)

// ErrNotFound is returned by API getters when the resource does not exist.
var ErrNotFound = errors.New("not found")

type EIP struct {
	ID      string
	Address string
}

type LB struct {
	ID         string
	Name       string
	VipAddress string
	VipPortID  string
	SubnetID   string
	Tags       map[string]string
	EIPs       []EIP
}

type CreateLBOpts struct {
	Name, Description, SubnetID, VpcID, L4FlavorID string
	AvailabilityZones                              []string
	Tags                                           map[string]string
	EIPIDs                                         []string
	NewEIPBandwidth                                int
}

type Listener struct {
	ID, Name, Protocol, PoolID string
	Port                       int
}

type Pool struct{ ID, MonitorID string }

type Member struct {
	ID, Address string
	Port        int
}

// MonitorOpts describes a pool health monitor. Port, URLPath, HTTPMethod and ExpectedCodes are set for HTTP monitors only.
type MonitorOpts struct {
	Name, Type                 string
	Delay, Timeout, MaxRetries int
	Port                       int
	URLPath, HTTPMethod        string
	ExpectedCodes              string
}

type Monitor struct {
	ID string
	MonitorOpts
}

// API is the subset of ELB v3 and EIP operations the controller needs.
// Mutating calls take the ELB ID so an implementation can wait for it to be ACTIVE.
// Deletes of a missing resource succeed.
type API interface {
	FindLoadBalancers(ctx context.Context, name string) ([]LB, error)
	GetLoadBalancer(ctx context.Context, id string) (*LB, error)
	CreateLoadBalancer(ctx context.Context, opts CreateLBOpts) (*LB, error)
	DeleteLoadBalancer(ctx context.Context, id string) error

	ListListeners(ctx context.Context, lbID string) ([]Listener, error)
	CreateListener(ctx context.Context, lbID, name, protocol string, port int) (*Listener, error)
	DeleteListener(ctx context.Context, lbID, id string) error

	GetPool(ctx context.Context, id string) (*Pool, error)
	CreatePool(ctx context.Context, lbID, listenerID, name, protocol string) (*Pool, error)
	DeletePool(ctx context.Context, lbID, id string) error

	ListMembers(ctx context.Context, poolID string) ([]Member, error)
	CreateMember(ctx context.Context, lbID, poolID, name, address, subnetID string, port int) error
	DeleteMember(ctx context.Context, lbID, poolID, id string) error

	GetMonitor(ctx context.Context, id string) (*Monitor, error)
	CreateMonitor(ctx context.Context, lbID, poolID string, opts MonitorOpts) error
	UpdateMonitor(ctx context.Context, lbID, id string, opts MonitorOpts) error
	DeleteMonitor(ctx context.Context, lbID, id string) error

	BindEIP(ctx context.Context, eipID, vipPortID string) error
	UnbindEIP(ctx context.Context, eipID string) error
	ReleaseEIP(ctx context.Context, eipID string) error
}
