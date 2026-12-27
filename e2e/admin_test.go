package e2e

import (
	"strings"
	"testing"
)

// The metrics name every backend, so only the admin listener serves them.
func TestMetricsArePrivate(t *testing.T) {
	be := startBackend(t, "A", false)
	f := startFerry(t, cfgJSON("", []string{be.addr}, oneRoute))
	if code, body, _ := get(t, client(), f.url("/metrics"), nil); code != 200 || body != "A" {
		t.Errorf("/metrics on the public listener: %d %.60q, want the answer of the backend", code, body)
	}
	if m := f.metrics(t); !strings.Contains(m, `ferry_backend_up{pool="p",backend="http://`+be.addr+`"} 1`) {
		t.Errorf("metrics on the admin listener:\n%s", m)
	}
	admin := "http://" + f.log.match(t, metricsRe, 0)
	if code, _, _ := get(t, client(), admin+"/", nil); code != 404 {
		t.Errorf("/ on the admin listener: %d, want 404", code)
	}

	// Without admin_listen there is no metrics page.
	none := startFerry(t, strings.Replace(cfgJSON("", []string{be.addr}, oneRoute), `"admin_listen":"127.0.0.1:0",`, "", 1))
	if code, body, _ := get(t, client(), none.url("/metrics"), nil); code != 200 || body != "A" {
		t.Errorf("/metrics without admin_listen: %d %.60q, want the answer of the backend", code, body)
	}
}
