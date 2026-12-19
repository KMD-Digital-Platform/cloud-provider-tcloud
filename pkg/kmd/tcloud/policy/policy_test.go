package policy

import (
	"errors"
	"reflect"
	"testing"

	k8slabels "k8s.io/apimachinery/pkg/labels"
)

func TestIsPublic(t *testing.T) {
	cases := []struct {
		name string
		ann  map[string]string
		want bool
	}{
		{"nil", nil, false},
		{"public without reason", map[string]string{AnnotationPublic: "true"}, false},
		{"public with blank reason", map[string]string{AnnotationPublic: "true", AnnotationPublicReason: "  "}, false},
		{"reason without public", map[string]string{AnnotationPublicReason: "partners"}, false},
		{"public false", map[string]string{AnnotationPublic: "false", AnnotationPublicReason: "x"}, false},
		{"public True spelling", map[string]string{AnnotationPublic: "True", AnnotationPublicReason: "x"}, false},
		{"declared", map[string]string{AnnotationPublic: "true", AnnotationPublicReason: "partners"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsPublic(c.ann); got != c.want {
				t.Fatalf("IsPublic = %v, want %v", got, c.want)
			}
		})
	}
}

func TestParseExposure(t *testing.T) {
	pub := map[string]string{AnnotationPublic: "true", AnnotationPublicReason: "partners"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range pub {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	only := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	cases := []struct {
		name    string
		ann     map[string]string
		want    Exposure
		wantErr error
	}{
		{"private plain", nil, Exposure{}, nil},
		{"public, no eip requested", pub, Exposure{Public: true}, nil},
		{"public, preallocated eips", with(AnnotationEIPIDs, "a, b"), Exposure{Public: true, EIPIDs: []string{"a", "b"}}, nil},
		{"public, new eip", with(AnnotationEIPBandwidth, "10"), Exposure{Public: true, NewEIPBandwidth: 10}, nil},
		{"public, existing elb", with(AnnotationELBID, "lb-1"), Exposure{Public: true, ELBID: "lb-1"}, nil},
		{"private asks eip ids", only(AnnotationEIPIDs, "a"), Exposure{}, ErrNotPublic},
		{"private asks new eip", only(AnnotationEIPBandwidth, "5"), Exposure{}, ErrNotPublic},
		{"private asks existing elb", only(AnnotationELBID, "lb-1"), Exposure{}, ErrNotPublic},
		{"public flag without reason asks eip", only(AnnotationPublic, "true", AnnotationEIPIDs, "a"), Exposure{}, ErrNotPublic},
		{"both eip ids and bandwidth", with(AnnotationEIPIDs, "a", AnnotationEIPBandwidth, "5"), Exposure{}, ErrInvalid},
		{"empty eip id entry", with(AnnotationEIPIDs, "a,,b"), Exposure{}, ErrInvalid},
		{"bandwidth not a number", with(AnnotationEIPBandwidth, "x"), Exposure{}, ErrInvalid},
		{"bandwidth zero", with(AnnotationEIPBandwidth, "0"), Exposure{}, ErrInvalid},
		{"bandwidth too large", with(AnnotationEIPBandwidth, "2001"), Exposure{}, ErrInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParseExposure(c.ann)
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("err = %v, want %v", err, c.wantErr)
			}
			if c.wantErr == nil && !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
			if c.wantErr != nil && !reflect.DeepEqual(got, Exposure{}) {
				t.Fatalf("a refusal must return the zero exposure, got %+v", got)
			}
		})
	}
}

func TestCheckOwnership(t *testing.T) {
	cases := []struct {
		name    string
		tags    map[string]string
		cluster string
		wantErr bool
	}{
		{"owned", map[string]string{TagCluster: "c1"}, "c1", false},
		{"no tags (api-server ELB)", nil, "c1", true},
		{"other cluster", map[string]string{TagCluster: "c2"}, "c1", true},
		{"unrelated tags", map[string]string{"env": "prod"}, "c1", true},
		{"empty tag value vs empty identity", map[string]string{TagCluster: ""}, "", true},
		{"no identity configured", map[string]string{TagCluster: "c1"}, "", true},
		{"prefix is not a match", map[string]string{TagCluster: "c1-other"}, "c1", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckOwnership(c.tags, c.cluster)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if err != nil && !errors.Is(err, ErrForeignELB) {
				t.Fatalf("err %v does not wrap ErrForeignELB", err)
			}
		})
	}
}

func TestParseNodeSelector(t *testing.T) {
	nodeLabels := map[string]string{"pool": "system", "zone": "a"}
	cases := []struct {
		name    string
		ann     map[string]string
		matches bool
		wantErr bool
	}{
		{"no annotation", nil, true, false},
		{"blank", map[string]string{AnnotationNodeSelector: "  "}, true, false},
		{"equality match", map[string]string{AnnotationNodeSelector: "pool=system"}, true, false},
		{"equality mismatch", map[string]string{AnnotationNodeSelector: "pool=workers"}, false, false},
		{"two terms all match", map[string]string{AnnotationNodeSelector: "pool=system, zone=a"}, true, false},
		{"two terms one mismatches", map[string]string{AnnotationNodeSelector: "pool=system,zone=b"}, false, false},
		{"key exists", map[string]string{AnnotationNodeSelector: "zone"}, true, false},
		{"key absent", map[string]string{AnnotationNodeSelector: "rack"}, false, false},
		{"malformed", map[string]string{AnnotationNodeSelector: "pool in ("}, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, err := ParseExposure(c.ann)
			if c.wantErr {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("err = %v, want ErrInvalid", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := e.NodeSelector == nil || e.NodeSelector.Matches(k8slabels.Set(nodeLabels))
			if got != c.matches {
				t.Fatalf("Matches = %v, want %v", got, c.matches)
			}
		})
	}
}
