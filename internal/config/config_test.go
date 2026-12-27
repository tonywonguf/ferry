package config

import (
	"strings"
	"testing"
	"time"
)

const good = `{
 "listen": ":8080",
 "pools": {"api": {"strategy": "least_requests", "backends": ["http://127.0.0.1:9001"]}, "web": {"backends": ["https://example.com"]}},
 "routes": [
  {"name": "api", "host": "Example.COM.", "path_prefix": "/api/", "pool": "api",
   "rate_limit": {"rate": 5, "burst": 10}, "auth": {"type": "jwt", "secret_env": "S"}},
  {"name": "web", "path_prefix": "/", "pool": "web"}
 ]}`

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseGood(t *testing.T) {
	c, err := Parse([]byte(good), env(map[string]string{"S": "shh"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Routes[0].Host != "example.com" || string(c.Routes[0].Auth.Secret) != "shh" {
		t.Errorf("route 0 = %+v", c.Routes[0])
	}
	if c.Routes[1].Auth.Type != "none" || c.Pools["web"].Strategy != RoundRobin || c.Pools["web"].HealthCheck != CheckHTTP {
		t.Errorf("defaults not applied: %+v %+v", c.Routes[1], c.Pools["web"])
	}
	if p := c.Pools["web"]; time.Duration(p.ConnectTimeout) != time.Second || time.Duration(p.ResponseTimeout) != 30*time.Second {
		t.Errorf("timeout defaults: %+v", p)
	}
	if time.Duration(c.Health.Interval) != 2*time.Second || c.Health.DownAfter != 3 || c.Health.UpAfter != 2 {
		t.Errorf("health defaults = %+v", c.Health)
	}
}

func TestTimeouts(t *testing.T) {
	parse := func(pool string) (Pool, error) {
		c, err := Parse([]byte(`{"listen":":1","pools":{"p":{"backends":["http://a"],`+pool+`}},"routes":[{"name":"r","path_prefix":"/","pool":"p"}]}`), nil)
		if err != nil {
			return Pool{}, err
		}
		return c.Pools["p"], nil
	}
	for in, want := range map[string][2]time.Duration{
		`"protocol":"http1"`:                                 {time.Second, 30 * time.Second},
		`"protocol":"h2c"`:                                   {time.Second, 0}, // gRPC streams can stay quiet for long
		`"protocol":"h2c","response_timeout":"3s"`:           {time.Second, 3 * time.Second},
		`"connect_timeout":"100ms","response_timeout":"60s"`: {100 * time.Millisecond, time.Minute},
	} {
		p, err := parse(in)
		if err != nil || time.Duration(p.ConnectTimeout) != want[0] || time.Duration(p.ResponseTimeout) != want[1] {
			t.Errorf("%s: %v %v %v, want %v", in, time.Duration(p.ConnectTimeout), time.Duration(p.ResponseTimeout), err, want)
		}
	}
	for _, in := range []string{`"connect_timeout":"-1s"`, `"response_timeout":"-1s"`, `"max_inflight":-1`} {
		if _, err := parse(in); err == nil {
			t.Errorf("%s: want an error", in)
		}
	}
}

func TestParseErrors(t *testing.T) {
	base := func(mod func(string) string) string { return mod(good) }
	tests := []struct {
		name string
		in   string
		env  map[string]string
		want string
	}{
		{"bad json", `{`, nil, "config:"},
		{"unknown field", `{"listen":":1","bogus":1}`, nil, "unknown field"},
		{"trailing", good + `{}`, map[string]string{"S": "x"}, "trailing"},
		{"no listen", base(func(s string) string { return strings.Replace(s, `":8080"`, `""`, 1) }), map[string]string{"S": "x"}, "listen is required"},
		{"missing env", good, nil, "environment variable S"},
		{"bad strategy", base(func(s string) string { return strings.Replace(s, "least_requests", "random", 1) }), map[string]string{"S": "x"}, "unknown strategy"},
		{"bad health check", base(func(s string) string {
			return strings.Replace(s, `"strategy"`, `"health_check": "icmp", "strategy"`, 1)
		}), map[string]string{"S": "x"}, "unknown health_check"},
		{"grpc check over http1", base(func(s string) string {
			return strings.Replace(s, `"strategy"`, `"health_check": "grpc", "strategy"`, 1)
		}), map[string]string{"S": "x"}, "needs protocol h2c or h2"},
		{"bad backend", base(func(s string) string { return strings.Replace(s, "http://127.0.0.1:9001", "127.0.0.1:9001", 1) }), map[string]string{"S": "x"}, "must be an http"},
		{"unknown pool", base(func(s string) string { return strings.Replace(s, `"pool": "web"`, `"pool": "nope"`, 1) }), map[string]string{"S": "x"}, "unknown pool"},
		{"bad prefix", base(func(s string) string { return strings.Replace(s, `"/api/"`, `"api"`, 1) }), map[string]string{"S": "x"}, "must start with /"},
		{"zero rate", base(func(s string) string { return strings.Replace(s, `"rate": 5`, `"rate": 0`, 1) }), map[string]string{"S": "x"}, "rate > 0"},
		{"zero burst", base(func(s string) string { return strings.Replace(s, `"burst": 10`, `"burst": 0`, 1) }), map[string]string{"S": "x"}, "burst >= 1"},
		{"bad auth", base(func(s string) string { return strings.Replace(s, `"jwt"`, `"basic"`, 1) }), map[string]string{"S": "x"}, "unknown auth type"},
		{"jwt no env name", base(func(s string) string { return strings.Replace(s, `"secret_env": "S"`, `"secret_env": ""`, 1) }), nil, "needs secret_env"},
		{"duplicate name", base(func(s string) string { return strings.Replace(s, `"name": "web"`, `"name": "api"`, 1) }), map[string]string{"S": "x"}, "duplicate"},
		{"empty name", base(func(s string) string { return strings.Replace(s, `"name": "web"`, `"name": ""`, 1) }), map[string]string{"S": "x"}, "name is required"},
		{"bad duration", `{"listen":":1","health":{"interval":5}}`, nil, "duration must be a string"},
		{"bad duration str", `{"listen":":1","health":{"interval":"fast"}}`, nil, "bad duration"},
		{"negative health", `{"listen":":1","health":{"down_after":-1}}`, nil, "must be positive"},
		{"no pools", `{"listen":":1"}`, nil, "pool is required"},
		{"no routes", `{"listen":":1","pools":{"a":{"backends":["http://x"]}}}`, nil, "route is required"},
		{"no backends", `{"listen":":1","pools":{"a":{"backends":[]}}}`, nil, "no backends"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.in), env(tc.env))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load("/nonexistent/ferry.json"); err == nil {
		t.Fatal("want error")
	}
}

func TestTransportFields(t *testing.T) {
	env := func(string) string { return "" }
	base := func(extra, pool string) string {
		return `{"listen":":1",` + extra + `"pools":{"p":{` + pool + `"backends":["http://b:1"]}},"routes":[{"name":"r","path_prefix":"/","pool":"p"}]}`
	}
	good := []string{
		base(`"tls":{"cert_file":"c","key_file":"k","client_ca_file":"ca"},`, ``),
		base(`"h2c":true,`, `"protocol":"h2c",`),
		base(``, `"protocol":"http1",`),
	}
	for _, g := range good {
		if _, err := Parse([]byte(g), env); err != nil {
			t.Errorf("%s: %v", g, err)
		}
	}
	bad := map[string]string{
		"tls without key":  base(`"tls":{"cert_file":"c"},`, ``),
		"tls with h2c":     base(`"tls":{"cert_file":"c","key_file":"k"},"h2c":true,`, ``),
		"unknown protocol": base(``, `"protocol":"spdy",`),
		"h2 on http":       base(``, `"protocol":"h2",`),
		"h2c on https":     strings.Replace(base(``, `"protocol":"h2c",`), "http://b", "https://b", 1),
	}
	for name, b := range bad {
		if _, err := Parse([]byte(b), env); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	c, _ := Parse([]byte(base(``, ``)), env)
	if c.Pools["p"].Protocol != ProtoHTTP1 {
		t.Errorf("default protocol = %q", c.Pools["p"].Protocol)
	}
}

func TestRequireExp(t *testing.T) {
	doc := func(auth string) string {
		return `{"listen":":1","pools":{"p":{"backends":["http://b:1"]}},"routes":[{"name":"r","path_prefix":"/","pool":"p","auth":` + auth + `}]}`
	}
	e := env(map[string]string{"S": "x"})
	c, err := Parse([]byte(doc(`{"type":"jwt","secret_env":"S"}`)), e)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Routes[0].Auth.ExpRequired() || c.Routes[0].Auth.RequireExp == nil || !*c.Routes[0].Auth.RequireExp {
		t.Error("require_exp must default to true for jwt routes")
	}
	c, err = Parse([]byte(doc(`{"type":"jwt","secret_env":"S","require_exp":false}`)), e)
	if err != nil {
		t.Fatal(err)
	}
	if c.Routes[0].Auth.ExpRequired() {
		t.Error("require_exp false must be kept")
	}
	if _, err := Parse([]byte(doc(`{"type":"none","require_exp":true}`)), e); err == nil || !strings.Contains(err.Error(), "require_exp needs auth type jwt") {
		t.Errorf("require_exp on a none route: err = %v", err)
	}
	if !(Auth{}).ExpRequired() {
		t.Error("zero Auth must require exp")
	}
}

func TestTrustedProxies(t *testing.T) {
	doc := func(list string) string {
		return `{"listen":":1","trusted_proxies":` + list + `,"pools":{"p":{"backends":["http://b:1"]}},"routes":[{"name":"r","path_prefix":"/","pool":"p"}]}`
	}
	c, err := Parse([]byte(doc(`["10.0.0.0/8"," 192.0.2.7 ","::ffff:172.16.0.0/108","2001:db8::/32","fd00::1","::ffff:198.51.100.9","10.1.2.3/8"]`)), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"10.0.0.0/8", "192.0.2.7/32", "172.16.0.0/12", "2001:db8::/32", "fd00::1/128", "198.51.100.9/32", "10.0.0.0/8"}
	if len(c.Trusted) != len(want) {
		t.Fatalf("trusted = %v", c.Trusted)
	}
	for i, w := range want {
		if c.Trusted[i].String() != w {
			t.Errorf("trusted[%d] = %s, want %s", i, c.Trusted[i], w)
		}
	}
	if c, err := Parse([]byte(doc(`["::ffff:0.0.0.0/96"]`)), env(nil)); err != nil || c.Trusted[0].String() != "0.0.0.0/0" {
		t.Errorf("mapped /96 (all IPv4): %v %v", c, err)
	}
	c, err = Parse([]byte(doc(`[]`)), env(nil))
	if err != nil || len(c.Trusted) != 0 {
		t.Errorf("empty list: %v %v", c.Trusted, err)
	}
	for _, bad := range []string{`["proxy.local"]`, `["10.0.0.0/33"]`, `["::ffff:10.0.0.0/64"]`, `[""]`} {
		if _, err := Parse([]byte(doc(bad)), env(nil)); err == nil || !strings.Contains(err.Error(), "trusted_proxies") {
			t.Errorf("%s: err = %v", bad, err)
		}
	}
}
