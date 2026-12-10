package gitlab

import (
	"net/http"
	"testing"
	"time"
)

func TestZeroTimeoutAllowsLongTransfers(t *testing.T) {
	c, err := New(Config{URL: "https://gitlab.example.com", Token: "test", Timeout: 0})
	if err != nil {
		t.Fatal(err)
	}
	if c.hc.Timeout != 0 {
		t.Fatalf("zero timeout acquired a whole-transfer deadline: %s", c.hc.Timeout)
	}
	tr := c.hc.Transport.(*http.Transport)
	if tr.ResponseHeaderTimeout != 60*time.Second {
		t.Fatalf("header timeout=%s", tr.ResponseHeaderTimeout)
	}
}
