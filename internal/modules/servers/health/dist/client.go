package dist

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxSeriesPerResponse bounds one query result when a source does not say.
const MaxSeriesPerResponse = 10000

// ErrUnsafeTarget is returned for a data source that points at a link-local,
// loopback or metadata address.
var ErrUnsafeTarget = errors.New("health monitoring: the data source address is not allowed")

// Series is one instant-vector sample.
type Series struct {
	Labels map[string]string
	Value  float64
	// Invalid marks NaN, ±Inf or a missing value: it cannot be a pass or a
	// failure of the target.
	Invalid bool
}

// Client queries one Prometheus-compatible source.
type Client struct {
	Source Source
	HTTP   *http.Client
}

// NewClient builds a client for a source: its timeout, TLS trust, optional
// custom CA and vault-backed authentication. Redirects are refused so
// credentials never travel to another origin.
func NewClient(src Source) (*Client, error) {
	u, err := url.Parse(src.BaseURL)
	if err != nil || u.Host == "" {
		return nil, errors.New("the data source has no usable base URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("the data source must be http:// or https://")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("the data source URL must not carry credentials, a query or a fragment")
	}
	dial := &safeDialer{timeout: src.Timeout()}
	tr := &http.Transport{
		Proxy:                 nil, // never through an environment proxy: that would dodge the address policy
		DialContext:           dial.DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: src.Timeout(),
		MaxIdleConns:          4,
		IdleConnTimeout:       60 * time.Second,
	}
	if src.CA != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(src.CA)) {
			return nil, errors.New("the custom CA is not a PEM certificate")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	hc := &http.Client{
		Transport:     tr,
		Timeout:       src.Timeout(),
		CheckRedirect: NoRedirect,
	}
	return &Client{Source: src, HTTP: hc}, nil
}

// NoRedirect is the client's redirect policy: a redirect is returned to the
// caller instead of followed, so credentials never travel to another origin.
// It is exported so a test can build a client that keeps the same guard.
func NoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Query runs an instant query and returns its vector (or one scalar as a
// single unlabelled series). Warnings and infos of the API are returned for
// the log, not turned into a verdict.
func (c *Client) Query(ctx context.Context, expr string, at time.Time, timeout time.Duration) ([]Series, []string, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, nil, errors.New("the query is empty")
	}
	if timeout <= 0 || timeout > c.Source.Timeout() {
		timeout = c.Source.Timeout()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	form := url.Values{
		"query":   {expr},
		"time":    {strconv.FormatFloat(float64(at.UnixNano())/1e9, 'f', 3, 64)},
		"timeout": {timeout.String()},
	}
	endpoint := strings.TrimRight(c.Source.BaseURL, "/") + "/api/v1/query"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Proxier health monitor")
	for k, v := range c.Source.Headers {
		req.Header.Set(k, v)
	}
	switch c.Source.AuthKind {
	case "basic":
		req.SetBasicAuth(c.Source.Username, c.Source.Secret)
	case "bearer":
		if c.Source.Secret != "" {
			req.Header.Set("Authorization", "Bearer "+c.Source.Secret)
		}
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// NoRedirect returns the redirect itself: refuse it here too, so a
		// client built without that policy still never follows one.
		return nil, nil, fmt.Errorf("%s redirected to another origin; redirects are not followed", c.Source.Key)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, nil, fmt.Errorf("%s answered %d: %s", c.Source.Key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	limit := c.Source.MaxBytes
	if limit <= 0 {
		limit = 8 << 20
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(body)) > limit {
		return nil, nil, fmt.Errorf("%s returned more than %d bytes", c.Source.Key, limit)
	}
	var out struct {
		Status    string          `json:"status"`
		Data      json.RawMessage `json:"data"`
		ErrorType string          `json:"errorType"`
		Error     string          `json:"error"`
		Warnings  []string        `json:"warnings"`
		Infos     []string        `json:"infos"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, nil, fmt.Errorf("%s returned invalid JSON: %w", c.Source.Key, err)
	}
	if out.Status != "success" {
		msg := out.Error
		if msg == "" {
			msg = out.ErrorType
		}
		return nil, out.Warnings, fmt.Errorf("%s refused the query: %s", c.Source.Key, msg)
	}
	var data struct {
		ResultType string            `json:"resultType"`
		Result     []json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(out.Data, &data); err != nil {
		return nil, out.Warnings, fmt.Errorf("%s returned no usable data: %w", c.Source.Key, err)
	}
	max := c.Source.MaxSeries
	if max <= 0 {
		max = MaxSeriesPerResponse
	}
	switch data.ResultType {
	case "vector":
		if len(data.Result) > max {
			return nil, out.Warnings, fmt.Errorf("%s returned %d series; the limit is %d", c.Source.Key, len(data.Result), max)
		}
		series := make([]Series, 0, len(data.Result))
		for _, raw := range data.Result {
			s, err := decodeSeries(raw)
			if err != nil {
				return nil, out.Warnings, fmt.Errorf("%s: %w", c.Source.Key, err)
			}
			series = append(series, s)
		}
		return series, append(out.Warnings, out.Infos...), nil
	case "scalar":
		if len(data.Result) != 2 {
			return nil, out.Warnings, fmt.Errorf("%s returned a scalar in the wrong shape", c.Source.Key)
		}
		v, err := parseSampleValue(data.Result[1])
		if err != nil {
			return nil, out.Warnings, err
		}
		return []Series{{Value: v, Invalid: isBadFloat(v)}}, append(out.Warnings, out.Infos...), nil
	default:
		return nil, out.Warnings, fmt.Errorf("%s returned result type %q; only instant vectors and scalars are supported", c.Source.Key, data.ResultType)
	}
}

func decodeSeries(raw json.RawMessage) (Series, error) {
	var s struct {
		Metric map[string]string `json:"metric"`
		Value  json.RawMessage   `json:"value"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return Series{}, fmt.Errorf("invalid series: %w", err)
	}
	var pair []json.RawMessage
	if err := json.Unmarshal(s.Value, &pair); err != nil || len(pair) != 2 {
		return Series{}, errors.New("a series has no value")
	}
	v, err := parseSampleValue(pair[1])
	if err != nil {
		return Series{}, err
	}
	if s.Metric == nil {
		s.Metric = map[string]string{}
	}
	return Series{Labels: s.Metric, Value: v, Invalid: isBadFloat(v)}, nil
}

func parseSampleValue(raw json.RawMessage) (float64, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, fmt.Errorf("the sample value %q is not a number", s)
		}
		return f, nil
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, errors.New("the sample value is not a number")
	}
	return f, nil
}

func isBadFloat(f float64) bool { return math.IsNaN(f) || math.IsInf(f, 0) }

// safeDialer resolves a host on every dial and connects only to allowed
// addresses: this closes the gap between checking a hostname and the connection
// (DNS rebinding). Private networks stay allowed on purpose: Prometheus is
// often in one.
type safeDialer struct{ timeout time.Duration }

func (d *safeDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("health monitoring: %s has no address", host)
	}
	var last error
	for _, ip := range ips {
		if !AllowedIP(ip.IP) {
			last = ErrUnsafeTarget
			continue
		}
		nd := net.Dialer{Timeout: cmpOr(d.timeout, 10*time.Second)}
		conn, err := nd.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	if last == nil {
		last = ErrUnsafeTarget
	}
	return nil, last
}

func cmpOr(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}

// AllowedIP rejects loopback, link-local (including 169.254.169.254), multicast,
// unspecified and broadcast addresses. RFC1918, ULA, CGNAT and the
// documentation ranges are allowed on purpose: an operator may deliberately
// monitor a private network, and a lab source may sit on a documentation
// address.
func AllowedIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		// "This network" (0.0.0.0/8) and the limited broadcast address.
		if ip4[0] == 0 || ip4.Equal(net.IPv4bcast) {
			return false
		}
	}
	return true
}

// ValidateSourceURL checks a URL without dialing, for the form and tests.
func ValidateSourceURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("the base URL must be an http:// or https:// address")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("the base URL must not carry credentials, a query or a fragment")
	}
	return nil
}
