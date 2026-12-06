package endpoint_test

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
)

const uuid1 = "6f1c2b7e-0d3a-4c8e-9a51-2f7d8e4b1a90"

func seedEndpoint() endpoint.Endpoint {
	return endpoint.Endpoint{
		Key: "main", Type: endpoint.VlessXHTTPTLS, Host: "nl-1.hosts.proxier.test", Port: 443, Credential: uuid1,
		Params: map[string]string{
			"path": "/0123456789abcdef", "sni": "nl-1.hosts.proxier.test", "mode": "stream-up", "fp": "chrome", "alpn": "h2",
		},
		DisplayName: "🇳🇱 Netherlands 1",
	}
}

func TestVlessXHTTPURIGolden(t *testing.T) {
	typ, ok := endpoint.Lookup(endpoint.VlessXHTTPTLS)
	if !ok {
		t.Fatal("the type is not registered")
	}
	want := "vless://" + uuid1 + "@nl-1.hosts.proxier.test:443?encryption=none&security=tls" +
		"&sni=nl-1.hosts.proxier.test&fp=chrome&host=nl-1.hosts.proxier.test&alpn=h2&type=xhttp" +
		"&path=%2F0123456789abcdef&mode=stream-up#%F0%9F%87%B3%F0%9F%87%B1%20Netherlands%201"
	if got := typ.URI(seedEndpoint()); got != want {
		t.Errorf("URI\n got %s\nwant %s", got, want)
	}
	// a template's own host= wins in the host parameter, nothing else moves
	e := seedEndpoint()
	e.Params["host"] = "front.example.com"
	if got := typ.URI(e); !strings.Contains(got, "&host=front.example.com&alpn=h2&") {
		t.Errorf("host param not used: %s", got)
	}
	// no name, no fragment
	e = seedEndpoint()
	e.DisplayName = ""
	if got := typ.URI(e); strings.Contains(got, "#") {
		t.Errorf("fragment without a name: %s", got)
	}
}

func rendered(mut func(*render.RenderedEndpoint)) render.RenderedEndpoint {
	s := seedEndpoint()
	e := render.RenderedEndpoint{Key: s.Key, Type: s.Type, Host: s.Host, Credential: s.Credential, Port: s.Port, Params: map[string]string{}}
	for k, v := range s.Params {
		e.Params[k] = v
	}
	if mut != nil {
		mut(&e)
	}
	return e
}

func TestVlessXHTTPFieldChecks(t *testing.T) {
	if got := endpoint.Check(rendered(nil)); len(got) != 0 {
		t.Fatalf("the seed endpoint is refused: %v", got)
	}
	for name, c := range map[string]struct {
		mut  func(*render.RenderedEndpoint)
		want string
	}{
		"path without slash": {func(e *render.RenderedEndpoint) { e.Params["path"] = "abc" }, "must start with /"},
		"path with a query":  {func(e *render.RenderedEndpoint) { e.Params["path"] = "/a?b" }, "may only hold"},
		"empty path":         {func(e *render.RenderedEndpoint) { delete(e.Params, "path") }, "params.path is missing"},
		"bad uuid":           {func(e *render.RenderedEndpoint) { e.Credential = "not-a-uuid" }, "must be a UUID"},
		"braced uuid":        {func(e *render.RenderedEndpoint) { e.Credential = "{" + uuid1 + "}" }, "must be a UUID"},
		"unknown mode":       {func(e *render.RenderedEndpoint) { e.Params["mode"] = "turbo" }, `params.mode "turbo"`},
		"unknown fp":         {func(e *render.RenderedEndpoint) { e.Params["fp"] = "unsafe" }, `params.fp "unsafe"`},
		"no sni":             {func(e *render.RenderedEndpoint) { e.Params["sni"] = "" }, "params.sni is missing"},
		"no alpn":            {func(e *render.RenderedEndpoint) { e.Params["alpn"] = " " }, "params.alpn is missing"},
		"no host":            {func(e *render.RenderedEndpoint) { e.Host = "" }, "the host is empty"},
	} {
		got := endpoint.Check(rendered(c.mut))
		if len(got) != 1 || !strings.Contains(got[0], c.want) {
			t.Errorf("%s: got %q, want one message with %q", name, got, c.want)
		}
	}
	// an unknown type is the manifest check's business
	if got := endpoint.Check(render.RenderedEndpoint{Type: "wireguard"}); got != nil {
		t.Errorf("unknown type: %v", got)
	}
}

func TestDisplayNames(t *testing.T) {
	if got := endpoint.DisplayName("🇳🇱", "Netherlands", 1, "main", false); got != "🇳🇱 Netherlands 1" {
		t.Errorf("one endpoint: %q", got)
	}
	if got := endpoint.DisplayName("🇳🇱", "Netherlands", 2, "backup", true); got != "🇳🇱 Netherlands 2 · backup" {
		t.Errorf("two endpoints: %q", got)
	}
	if got := endpoint.DisplayName("", "Home", 3, "main", false); got != "Home 3" {
		t.Errorf("no flag: %q", got)
	}
}

func TestProxyConfigShape(t *testing.T) {
	typ, _ := endpoint.Lookup(endpoint.VlessXHTTPTLS)
	b, err := typ.ProxyConfig(seedEndpoint(), endpoint.ProxyOptions{Address: "127.0.0.1", Port: 8443, PinCert: strings.Repeat("ab", 32)})
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Log       map[string]string
		Inbounds  []any
		Outbounds []struct {
			Protocol string
			Settings struct {
				Vnext []struct {
					Address string
					Port    int
					Users   []map[string]string
				}
			}
			StreamSettings struct {
				Network, Security string
				TLSSettings       map[string]any
				XHTTPSettings     map[string]string
			}
		}
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	o := cfg.Outbounds[0]
	v := o.Settings.Vnext[0]
	if cfg.Log["loglevel"] != "none" || cfg.Log["access"] != "none" || len(cfg.Inbounds) != 0 {
		t.Errorf("log or inbounds: %+v", cfg)
	}
	if o.Protocol != "vless" || v.Address != "127.0.0.1" || v.Port != 8443 || v.Users[0]["id"] != uuid1 || v.Users[0]["encryption"] != "none" {
		t.Errorf("outbound: %+v", o)
	}
	if o.StreamSettings.Network != "xhttp" || o.StreamSettings.Security != "tls" ||
		o.StreamSettings.TLSSettings["serverName"] != "nl-1.hosts.proxier.test" || o.StreamSettings.TLSSettings["fingerprint"] != "chrome" ||
		o.StreamSettings.XHTTPSettings["path"] != "/0123456789abcdef" || o.StreamSettings.XHTTPSettings["host"] != "nl-1.hosts.proxier.test" {
		t.Errorf("stream settings: %+v", o.StreamSettings)
	}
	// without options it connects to the endpoint itself
	b, _ = typ.ProxyConfig(seedEndpoint(), endpoint.ProxyOptions{})
	if !strings.Contains(string(b), `"address":"nl-1.hosts.proxier.test","port":443`) || strings.Contains(string(b), "pinnedPeerCertSha256") {
		t.Errorf("defaults: %s", b)
	}
	// a broken endpoint gives no config
	e := seedEndpoint()
	e.Params["mode"] = "x"
	if _, err := typ.ProxyConfig(e, endpoint.ProxyOptions{}); err == nil {
		t.Error("a broken endpoint built a config")
	}
}

func TestMaskedURI(t *testing.T) {
	e := seedEndpoint()
	full, err := endpoint.URI(e)
	if err != nil {
		t.Fatal(err)
	}
	got, err := endpoint.MaskedURI(e)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer(uuid1, "••••••••", "%2F0123456789abcdef", "%2F••••••••").Replace(full)
	if got != want {
		t.Errorf("masked\n got %s\nwant %s", got, want)
	}
	if strings.Contains(got, uuid1) || strings.Contains(got, "0123456789abcdef") {
		t.Errorf("a secret is left: %s", got)
	}
	// masking leaves the endpoint itself alone
	if e.Credential != uuid1 || e.Params["path"] != "/0123456789abcdef" {
		t.Errorf("the endpoint changed: %+v", e)
	}
	e.Type = "wireguard"
	if _, err := endpoint.URI(e); err == nil {
		t.Error("an unknown type has a URI")
	}
	if _, err := endpoint.MaskedURI(e); err == nil {
		t.Error("an unknown type has a masked URI")
	}
}

func TestXHTTPExtraRoundTrip(t *testing.T) {
	raw := `{"xPaddingBytes":"100-1000","xmux":{"maxConnections":2,"cMaxReuseTimes":0,"hMaxRequestTimes":"600-900","hMaxReusableSecs":"1800-3000","hKeepAlivePeriod":30},"noGRPCHeader":false}`
	e := seedEndpoint()
	e.Params["extra"] = raw
	typ, _ := endpoint.Lookup(endpoint.VlessXHTTPTLS)
	if errs := typ.Check(rendered(func(r *render.RenderedEndpoint) { r.Params["extra"] = raw })); len(errs) != 0 {
		t.Fatalf("extra refused: %v", errs)
	}
	uri := typ.URI(e)
	if strings.Count(uri, "&extra=") != 1 {
		t.Fatalf("extra appears once? %s", uri)
	}
	// exactly one escaping pass: extracting and unescaping gives the object
	part := uri[strings.Index(uri, "&extra=")+len("&extra="):]
	if i := strings.IndexAny(part, "#&"); i >= 0 {
		part = part[:i]
	}
	decoded, err := url.QueryUnescape(part)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(decoded), &got); err != nil {
		t.Fatalf("extra is not JSON after one unescape: %q: %v", decoded, err)
	}
	if got["xPaddingBytes"] != "100-1000" {
		t.Errorf("padding: %+v", got)
	}
	xmux := got["xmux"].(map[string]any)
	if xmux["cMaxReuseTimes"] != float64(0) || xmux["hKeepAlivePeriod"] != float64(30) {
		t.Errorf("xmux loses zero or number: %+v", xmux)
	}
	if got["noGRPCHeader"] != false {
		t.Errorf("explicit false is lost: %+v", got)
	}

	// the native config keeps extra as an object, not a JSON string
	b, err := typ.ProxyConfig(e, endpoint.ProxyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	stream := cfg["outbounds"].([]any)[0].(map[string]any)["streamSettings"].(map[string]any)
	xs := stream["xhttpSettings"].(map[string]any)
	if _, ok := xs["extra"]; ok {
		t.Errorf("extra stayed a string setting: %+v", xs)
	}
	if xs["xPaddingBytes"] != "100-1000" || xs["path"] != "/0123456789abcdef" {
		t.Errorf("xhttpSettings: %+v", xs)
	}
	if _, ok := xs["xmux"].(map[string]any); !ok {
		t.Errorf("xmux not an object: %+v", xs)
	}

	// the masked URI hides nested secret values
	e.Params["extra"] = `{"xPaddingKey":"secret","headers":{"X-Token":"abc"},"downloadSettings":{"security":"tls"}}`
	masked, err := endpoint.MaskedURI(e)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(masked, "secret") || strings.Contains(masked, "abc") || strings.Contains(masked, "downloadSettings") {
		t.Errorf("a secret survives masking: %s", masked)
	}
	if !strings.Contains(decoded, "xPaddingBytes") {
		t.Errorf("the round trip lost extra: %s", decoded)
	}
}

func TestXHTTPExtraRefusals(t *testing.T) {
	for name, raw := range map[string]string{
		"not json":      `{`,
		"array":         `[1]`,
		"string":        `"x"`,
		"trailing":      `{} {}`,
		"duplicate":     `{"xmux":{"maxConnections":1,"maxConnections":2}}`,
		"host conflict": `{"host":"evil.example"}`,
		"path conflict": `{"path":"/evil"}`,
		"bad bool":      `{"noGRPCHeader":"yes"}`,
		"bad range":     `{"xPaddingBytes":"a-b"}`,
		"bad headers":   `{"headers":{"X":"a"},"xmux":{"maxConnections":true}}`,
		"too big":       `{"x":"` + strings.Repeat("a", endpoint.MaxExtraBytes) + `"}`,
	} {
		e := seedEndpoint()
		e.Params["extra"] = raw
		typ, _ := endpoint.Lookup(endpoint.VlessXHTTPTLS)
		if errs := typ.Check(rendered(func(r *render.RenderedEndpoint) { r.Params["extra"] = raw })); len(errs) == 0 {
			t.Errorf("%s: accepted %q", name, raw)
		}
	}
	// blank is absent, {} is present but empty
	if errs := endpoint.Check(rendered(func(r *render.RenderedEndpoint) { r.Params["extra"] = "  " })); len(errs) != 0 {
		t.Errorf("blank extra refused: %v", errs)
	}
}

func TestXHTTPExtraUnknownFieldWarns(t *testing.T) {
	e := rendered(func(r *render.RenderedEndpoint) { r.Params["extra"] = `{"futureSetting":1}` })
	w := endpoint.Warnings(e)
	if len(w) != 1 || !strings.Contains(w[0], "futureSetting") {
		t.Fatalf("warning: %v", w)
	}
	// the unknown field is preserved in the URI
	ep := seedEndpoint()
	ep.Params["extra"] = `{"futureSetting":1}`
	typ, _ := endpoint.Lookup(endpoint.VlessXHTTPTLS)
	if uri := typ.URI(ep); !strings.Contains(uri, "futureSetting") {
		t.Errorf("unknown field dropped: %s", uri)
	}
}

func TestXHTTPExtraSemanticConflicts(t *testing.T) {
	for name, raw := range map[string]string{
		"xmux both":            `{"xmux":{"maxConnections":2,"maxConcurrency":2}}`,
		"uplink placement":     `{"uplinkDataPlacement":"header"}`,
		"padding placement":    `{"xPaddingPlacement":"somewhere"}`,
		"padding disabled":     `{"xPaddingBytes":"0-1000"}`,
		"nested extra":         `{"extra":{"xPaddingBytes":1}}`,
		"session id placement": `{"sessionIDPlacement":"nowhere"}`,
	} {
		e := seedEndpoint()
		e.Params["extra"] = raw
		typ, _ := endpoint.Lookup(endpoint.VlessXHTTPTLS)
		if errs := typ.Check(rendered(func(r *render.RenderedEndpoint) { r.Params["extra"] = raw })); len(errs) == 0 {
			t.Errorf("%s: accepted %q", name, raw)
		}
	}
	// packet-up makes an uplink header placement valid.
	e := seedEndpoint()
	e.Params["mode"] = "packet-up"
	e.Params["extra"] = `{"uplinkDataPlacement":"header"}`
	typ, _ := endpoint.Lookup(endpoint.VlessXHTTPTLS)
	if errs := typ.Check(rendered(func(r *render.RenderedEndpoint) {
		r.Params["mode"] = "packet-up"
		r.Params["extra"] = `{"uplinkDataPlacement":"header"}`
	})); len(errs) != 0 {
		t.Errorf("packet-up uplink header refused: %v", errs)
	}
}

func TestXHTTPExtraEmptyObjectIsPresent(t *testing.T) {
	e := seedEndpoint()
	e.Params["extra"] = "{}"
	typ, _ := endpoint.Lookup(endpoint.VlessXHTTPTLS)
	uri := typ.URI(e)
	if !strings.Contains(uri, "&extra=%7B%7D") {
		t.Errorf("{} is not kept distinct: %s", uri)
	}
	if errs := typ.Check(rendered(func(r *render.RenderedEndpoint) { r.Params["extra"] = "{}" })); len(errs) != 0 {
		t.Errorf("{} refused: %v", errs)
	}
}

func TestIPv6URIHasBrackets(t *testing.T) {
	e := seedEndpoint()
	e.Host = "2001:db8::1"
	typ, _ := endpoint.Lookup(endpoint.VlessXHTTPTLS)
	uri := typ.URI(e)
	if !strings.Contains(uri, "@[2001:db8::1]:443?") {
		t.Errorf("IPv6 URI: %s", uri)
	}
	var cfg map[string]any
	b, err := typ.ProxyConfig(e, endpoint.ProxyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	addr := cfg["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)["vnext"].([]any)[0].(map[string]any)["address"]
	if addr != "2001:db8::1" {
		t.Errorf("native address keeps brackets: %v", addr)
	}

	// A bracketed literal is accepted too and never leaks brackets into the URI.
	e.Host = "[2001:db8::2]"
	if uri := typ.URI(e); !strings.Contains(uri, "@[2001:db8::2]:443?") || strings.Contains(uri, "[[") {
		t.Errorf("bracketed IPv6 URI: %s", uri)
	}
	b, err = typ.ProxyConfig(e, endpoint.ProxyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	addr = cfg["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)["vnext"].([]any)[0].(map[string]any)["address"]
	if addr != "2001:db8::2" {
		t.Errorf("bracketed native address: %v", addr)
	}
}

// h2Params is a JSON object in the pinned core, not a string: a template that
// passes one must not be refused as a type error.
func TestXHTTPExtraH2ParamsObject(t *testing.T) {
	raw := `{"h2Params":{"maxConcurrentStreams":100}}`
	x, err := endpoint.ParseExtra(raw)
	if err != nil {
		t.Fatalf("h2Params object refused: %v", err)
	}
	if x.Empty() {
		t.Fatal("h2Params was dropped")
	}
	if _, err := endpoint.ParseExtra(`{"h2Params":"not an object"}`); err == nil {
		t.Fatal("a string h2Params was accepted")
	}
}
