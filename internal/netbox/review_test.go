package netbox

import (
	"net/http"
	"strings"
	"testing"
)

func TestScopedDeviceDoesNotAdoptOtherTenant(t *testing.T) {
	src, dst := region(0, "1500"), region(100, "1500")
	tenant := dst.add("tenancy/tenants", Object{"name": "Other", "slug": "other"})
	dst.snap["dcim/devices"][0]["tenant"] = ref(tenant)
	got := actions(plan(t, "4.3.5", "4.3.5", src.snap, dst.snap))["dcim/devices node-1"]
	if got.Action != ActionCreate {
		t.Fatalf("got %+v, want create", got)
	}
}

func TestZeroTimeoutDisablesExchangeDeadline(t *testing.T) {
	c, err := New(Config{URL: "https://example.com", Token: "test", Timeout: 0})
	if err != nil {
		t.Fatal(err)
	}
	if c.hc.Timeout != 0 {
		t.Errorf("timeout = %s", c.hc.Timeout)
	}
	if c.hc.Transport.(*http.Transport).ResponseHeaderTimeout == 0 {
		t.Fatal("header timeout disabled")
	}
}

func TestMediaContentCompared(t *testing.T) {
	x := newIndex(nil, nil)
	f := Field{Name: "image", Kind: kindFile}
	a := Object{"image": "https://example.com/a", "_koc_media_image": "sha256:a"}
	b := Object{"image": "https://example.com/b", "_koc_media_image": "sha256:b"}
	if equalValues(x.value(f, a), x.value(f, b)) {
		t.Fatal("different contents compare equal")
	}
}

func TestReadBoundedRejectsOverflow(t *testing.T) {
	if _, err := readBounded(strings.NewReader("12345"), 4); err == nil {
		t.Fatal("oversized data accepted")
	}
}

func TestUnreadableMediaIsUnchecked(t *testing.T) {
	src, dst := region(0, "1500"), region(100, "1500")
	src.snap["dcim/device-types"][0]["front_image"] = "https://example.com/a"
	dst.snap["dcim/device-types"][0]["front_image"] = "https://example.com/b"
	p := plan(t, "4.3.5", "4.3.5", src.snap, dst.snap)
	for _, c := range p.Changes {
		if c.Endpoint == "dcim/device-types" {
			if c.Action != ActionUnchecked {
				t.Fatalf("got %+v", c)
			}
			return
		}
	}
	t.Fatal("device type missing")
}

func TestReadBoundedAcceptsExactLimit(t *testing.T) {
	data, err := readBounded(strings.NewReader("1234"), 4)
	if err != nil || string(data) != "1234" {
		t.Fatalf("%q: %v", data, err)
	}
}

func TestPrefixDoesNotAdoptOtherVRF(t *testing.T) {
	src, dst := region(0, "1500"), region(100, "1500")
	sv := src.add("ipam/vrfs", Object{"name": "red", "rd": "64512:1"})
	dv := dst.add("ipam/vrfs", Object{"name": "blue", "rd": "64512:2"})
	src.add("ipam/prefixes", Object{"prefix": "192.0.2.0/24", "vrf": ref(sv)})
	dst.add("ipam/prefixes", Object{"prefix": "192.0.2.0/24", "vrf": ref(dv)})
	for _, c := range plan(t, "4.3.5", "4.3.5", src.snap, dst.snap).Changes {
		if c.Endpoint == "ipam/prefixes" {
			if c.Action != ActionCreate {
				t.Fatalf("got %+v", c)
			}
			return
		}
	}
	t.Fatal("prefix missing")
}

func TestPreserveDestinationOnlyImage(t *testing.T) {
	fields := []Field{{Name: "front_image", Kind: kindFile}}
	dst := Object{"front_image": "https://example.com/image"}
	if diff := (&planner{}).diff(fields, Object{}, dst); len(diff) != 0 || uncheckedMedia(fields, Object{}, dst) != "" {
		t.Fatalf("unexpected image change: %v", diff)
	}
}

func TestAmbiguousDestinationBlocksDependents(t *testing.T) {
	src, dst := region(0, "1500"), region(100, "9000")
	dst.add("dcim/sites", Object{"name": "Site 1", "slug": "site-1"})
	got := actions(plan(t, "4.3.5", "4.6.0", src.snap, dst.snap))
	if got["dcim/interfaces node-1 / eth0"].Action != ActionUnresolved {
		t.Fatalf("dependent was not blocked: %v", got)
	}
}

func TestUnassignedIPScope(t *testing.T) {
	for _, mode := range []string{"tenant", "vrf", "duplicate", "other interface"} {
		t.Run(mode, func(t *testing.T) {
			src, dst := region(0, "1500"), region(100, "1500")
			ip := dst.snap["ipam/ip-addresses"][0]
			delete(ip, "assigned_object_type")
			delete(ip, "assigned_object_id")
			want := ActionCreate
			switch mode {
			case "tenant":
				ip["tenant"] = ref(dst.snap["tenancy/tenants"][0])
			case "vrf":
				ip["vrf"] = ref(dst.add("ipam/vrfs", Object{"name": "other", "rd": "65535:1"}))
			case "duplicate":
				dst.add("ipam/ip-addresses", Object{"address": ip["address"]})
				want = ActionAmbiguous
			case "other interface":
				ip["assigned_object_type"] = "dcim.interface"
				ip["assigned_object_id"] = dst.add("dcim/interfaces", Object{"name": "eth1", "device": ref(dst.snap["dcim/devices"][0])})["id"]
			}
			got := actions(plan(t, "4.3.5", "4.6.0", src.snap, dst.snap))["ipam/ip-addresses 192.0.2.10/24"]
			if got.Action != want {
				t.Fatalf("got %+v, want %s", got, want)
			}
		})
	}
}

func TestWriteFailureValidation(t *testing.T) {
	msg := writeFailure(nil, &APIError{Status: http.StatusBadRequest, Message: `{"address":["Duplicate IP address found."],"password":["sensitive"],"detail":["https://example.com/?token=sensitive"]}`})
	if !strings.Contains(msg, "address: Duplicate IP address found.") || strings.Contains(msg, "sensitive") {
		t.Fatal(msg)
	}
}
