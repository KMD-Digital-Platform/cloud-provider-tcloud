// Package policy holds the pure authorization checks of the KMD T Cloud ELB v3 service controller.
package policy

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/labels"
)

const (
	// AnnotationPublic and AnnotationPublicReason are the ADR-0117 public declaration and its classification.
	AnnotationPublic       = "networking.ddip.icp/public"
	AnnotationPublicReason = "networking.ddip.icp/public-reason"

	AnnotationELBID        = "loadbalancer.tcloud.kmd.dk/id"
	AnnotationEIPIDs       = "loadbalancer.tcloud.kmd.dk/eip-ids"
	AnnotationEIPBandwidth = "loadbalancer.tcloud.kmd.dk/eip-bandwidth"
	// AnnotationNodeSelector is a label selector that limits the pool members to the nodes it matches.
	AnnotationNodeSelector = "loadbalancer.tcloud.kmd.dk/node-selector"

	// TagCluster marks an ELB as created by the controller of the cluster named in the value.
	TagCluster = "kmd-cluster"
	// TagEIPCreated marks an ELB whose EIP was created by the controller and is released with it.
	TagEIPCreated = "kmd-eip-created"

	maxEIPBandwidthMbit = 2000
)

var (
	// ErrNotPublic is returned when a Service asks for an EIP or an existing ELB without being declared public.
	ErrNotPublic = errors.New("not declared public")
	// ErrForeignELB is returned when an ELB does not carry this cluster's tag.
	ErrForeignELB = errors.New("load balancer is not owned by this cluster")
	// ErrInvalid is returned for malformed exposure annotations.
	ErrInvalid = errors.New("invalid exposure annotation")
)

// Exposure is what a Service may have beyond a private ELB.
type Exposure struct {
	Public bool
	// EIPIDs are pre-allocated EIPs to bind; they are never released.
	EIPIDs []string
	// NewEIPBandwidth, when > 0, asks for a new EIP of that bandwidth, released with the ELB.
	NewEIPBandwidth int
	// ELBID names an existing ELB to bind instead of creating one.
	ELBID string
	// NodeSelector limits the pool members; it is nil, meaning every node, when the annotation is absent or blank.
	NodeSelector labels.Selector
}

// IsPublic reports whether the Service is declared public with a non-empty classification (ADR-0117 4 and 6).
func IsPublic(annotations map[string]string) bool {
	return annotations[AnnotationPublic] == "true" && strings.TrimSpace(annotations[AnnotationPublicReason]) != ""
}

// ParseExposure derives the allowed exposure; any EIP or ELB-binding request without a public declaration is refused.
func ParseExposure(annotations map[string]string) (Exposure, error) {
	e := Exposure{Public: IsPublic(annotations)}
	ids := strings.TrimSpace(annotations[AnnotationEIPIDs])
	bw := strings.TrimSpace(annotations[AnnotationEIPBandwidth])
	e.ELBID = strings.TrimSpace(annotations[AnnotationELBID])
	if raw := strings.TrimSpace(annotations[AnnotationNodeSelector]); raw != "" {
		sel, err := labels.Parse(raw)
		if err != nil {
			return Exposure{}, fmt.Errorf("%w: %s: %v", ErrInvalid, AnnotationNodeSelector, err)
		}
		e.NodeSelector = sel
	}

	requested := ids != "" || bw != "" || e.ELBID != ""
	if requested && !e.Public {
		return Exposure{}, fmt.Errorf("%w: %s, %s and %s need %s=true with a non-empty %s",
			ErrNotPublic, AnnotationEIPIDs, AnnotationEIPBandwidth, AnnotationELBID, AnnotationPublic, AnnotationPublicReason)
	}
	if ids != "" && bw != "" {
		return Exposure{}, fmt.Errorf("%w: %s and %s are mutually exclusive", ErrInvalid, AnnotationEIPIDs, AnnotationEIPBandwidth)
	}
	if ids != "" {
		for _, id := range strings.Split(ids, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				return Exposure{}, fmt.Errorf("%w: empty entry in %s", ErrInvalid, AnnotationEIPIDs)
			}
			e.EIPIDs = append(e.EIPIDs, id)
		}
	}
	if bw != "" {
		n, err := strconv.Atoi(bw)
		if err != nil || n < 1 || n > maxEIPBandwidthMbit {
			return Exposure{}, fmt.Errorf("%w: %s must be an integer 1-%d", ErrInvalid, AnnotationEIPBandwidth, maxEIPBandwidthMbit)
		}
		e.NewEIPBandwidth = n
	}
	return e, nil
}

// CheckOwnership refuses any ELB that does not carry this cluster's tag.
func CheckOwnership(tags map[string]string, clusterID string) error {
	if clusterID == "" {
		return fmt.Errorf("%w: no cluster identity configured", ErrForeignELB)
	}
	if got, ok := tags[TagCluster]; !ok || got != clusterID {
		return ErrForeignELB
	}
	return nil
}
