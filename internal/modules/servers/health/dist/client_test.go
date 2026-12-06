package dist

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func okServer(t *testing.T, body string) (*httptest.Server, *Client) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/query" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("form: %v", err)
		}
		if r.Form.Get("query") == "" {
			t.Errorf("no query")
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	src := Source{Key: "prom", BaseURL: srv.URL, TimeoutMS: 5000, MaxSeries: 100, MaxBytes: 1 << 20}
	return srv, &Client{Source: src, HTTP: srv.Client()}
}

func TestQueryVectorAndScalar(t *testing.T) {
	_, c := okServer(t, `{"status":"success","data":{"resultType":"vector","result":[
		{"metric":{"probe":"ru","vantage":"moscow"},"value":[1700000000,"1"]},
		{"metric":{"probe":"de"},"value":[1700000000,"0"]}]}}`)
	got, _, err := c.Query(context.Background(), "up", time.Unix(1700000000, 0), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Value != 1 || got[1].Value != 0 || got[0].Labels["probe"] != "ru" {
		t.Fatalf("got %+v", got)
	}

	_, c = okServer(t, `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"0.5"]}}`)
	got, _, err = c.Query(context.Background(), "scalar(up)", time.Now(), time.Second)
	if err != nil || len(got) != 1 || got[0].Value != 0.5 {
		t.Fatalf("scalar: %+v %v", got, err)
	}
}

func TestQueryRefusesErrorsAndLimits(t *testing.T) {
	cases := []string{
		`{"status":"error","errorType":"bad_data","error":"parse error"}`,
		`{"status":"success","data":{"resultType":"matrix","result":[]}}`,
		`not json`,
	}
	for _, body := range cases {
		_, c := okServer(t, body)
		if _, _, err := c.Query(context.Background(), "up", time.Now(), time.Second); err == nil {
			t.Errorf("%s: accepted", body)
		}
	}

	// A NaN vector series is not an error: it is an invalid value.
	_, c := okServer(t, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"probe":"ru"},"value":[1,"NaN"]}]}}`)
	got, _, err := c.Query(context.Background(), "up", time.Now(), time.Second)
	if err != nil || len(got) != 1 || !got[0].Invalid {
		t.Fatalf("NaN: %+v %v", got, err)
	}

	// A source error never travels as a target failure: the caller normalizes.
	_, c = okServer(t, `{"status":"error","error":"boom"}`)
	if _, _, err := c.Query(context.Background(), "up", time.Now(), time.Second); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error not surfaced: %v", err)
	}
}

func TestQueryRefusesOversizedResponseAndSeries(t *testing.T) {
	src := Source{Key: "prom", BaseURL: "http://example.test", TimeoutMS: 5000, MaxSeries: 1, MaxBytes: 64}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"1"]},{"metric":{},"value":[1,"2"]}]}}`))
	}))
	defer srv.Close()
	src.BaseURL = srv.URL
	c := &Client{Source: src, HTTP: srv.Client()}
	if _, _, err := c.Query(context.Background(), "up", time.Now(), time.Second); err == nil {
		t.Fatal("series limit not enforced")
	}
	src.MaxBytes = 16
	c = &Client{Source: src, HTTP: srv.Client()}
	if _, _, err := c.Query(context.Background(), "up", time.Now(), time.Second); err == nil {
		t.Fatal("byte limit not enforced")
	}
}

func TestNewClientRefusesBadURLs(t *testing.T) {
	for _, u := range []string{"", "ftp://x", "http://u:p@x", "http://x/?q=1", "http://x/#f", "://bad"} {
		if _, err := NewClient(Source{BaseURL: u, TimeoutMS: 1000}); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestAllowedIP(t *testing.T) {
	bad := []string{"127.0.0.1", "::1", "169.254.169.254", "169.254.1.1", "0.0.0.0", "::", "224.0.0.1", "ff02::1", "fe80::1", "255.255.255.255", "0.1.2.3"}
	for _, s := range bad {
		if AllowedIP(net.ParseIP(s)) {
			t.Errorf("%s allowed", s)
		}
	}
	good := []string{"10.0.0.1", "192.168.1.1", "172.16.0.1", "100.64.0.1", "203.0.113.10", "2001:db8::1", "fd00::1"}
	for _, s := range good {
		if !AllowedIP(net.ParseIP(s)) {
			t.Errorf("%s refused", s)
		}
	}
	if AllowedIP(nil) {
		t.Error("nil allowed")
	}
}

func TestSafeDialerRefusesLoopback(t *testing.T) {
	d := &safeDialer{timeout: time.Second}
	_, err := d.DialContext(context.Background(), "tcp", "127.0.0.1:9090")
	if err == nil {
		t.Fatal("loopback dialed")
	}
}

func TestValidateSourceURL(t *testing.T) {
	if err := ValidateSourceURL("https://prom.example.com"); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("https://prom.example.com")
	if u.Host == "" {
		t.Fatal("no host")
	}
	for _, s := range []string{"http://u:p@x", "http://x/?a=1", "http://x/#f", "ftp://x"} {
		if err := ValidateSourceURL(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

// A redirect is not followed: credentials must never travel to another origin.
func TestClientDoesNotFollowRedirects(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/v1/query", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)
	c := &Client{Source: Source{Key: "prom", BaseURL: redirector.URL, TimeoutMS: 2000,
		AuthKind: "bearer", Secret: "s3cr3t", MaxSeries: 10, MaxBytes: 1 << 20}, HTTP: &http.Client{
		CheckRedirect: NoRedirect, Timeout: 2 * time.Second}}
	if _, _, err := c.Query(context.Background(), "up", time.Now(), time.Second); err == nil {
		t.Fatal("a redirect was accepted")
	}
	if leaked != "" {
		t.Fatalf("the bearer token reached the redirect target: %q", leaked)
	}
}

// A cancelled context ends the request instead of waiting out the timeout.
func TestQueryHonoursCancellation(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	t.Cleanup(func() { close(block); srv.Close() })
	c := &Client{Source: Source{Key: "prom", BaseURL: srv.URL, TimeoutMS: 30000, MaxSeries: 10, MaxBytes: 1 << 20},
		HTTP: srv.Client()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if _, _, err := c.Query(ctx, "up", time.Now(), 30*time.Second); err == nil {
		t.Fatal("a cancelled query succeeded")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("cancellation took %s", time.Since(start))
	}
}

// A base URL with a path prefix keeps it: VictoriaMetrics and Thanos are often
// served under one.
func TestQueryKeepsTheBasePathPrefix(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	t.Cleanup(srv.Close)
	c := &Client{Source: Source{Key: "prom", BaseURL: srv.URL + "/prometheus/", TimeoutMS: 2000,
		MaxSeries: 10, MaxBytes: 1 << 20}, HTTP: srv.Client()}
	if _, _, err := c.Query(context.Background(), "up", time.Now(), time.Second); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/prometheus/api/v1/query" {
		t.Fatalf("path %q", gotPath)
	}
}
