package endpoint

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	xconf "github.com/xtls/xray-core/infra/conf"
)

// MaxExtraBytes bounds params.extra. It is runtime endpoint configuration,
// rendered from a template version; a huge blob would reach every client URI.
const MaxExtraBytes = 32 << 10

// extraKnownFields are the XHTTP settings of the pinned xray-core revision
// (transport/internet/splithttp/config.proto). A field that is not here is
// kept and reported as a warning: a newer core may understand it, but this
// Proxier cannot promise it.
var extraKnownFields = map[string]extraKind{
	"headers":              extraHeaders,
	"xPaddingBytes":        extraRange,
	"noGRPCHeader":         extraBool,
	"noSSEHeader":          extraBool,
	"scMaxEachPostBytes":   extraRange,
	"scMinPostsIntervalMs": extraRange,
	"scMaxBufferedPosts":   extraInt,
	"scStreamUpServerSecs": extraRange,
	"xmux":                 extraXMUX,
	"downloadSettings":     extraObject,
	"xPaddingObfsMode":     extraBool,
	"xPaddingKey":          extraString,
	"xPaddingHeader":       extraString,
	"xPaddingPlacement":    extraString,
	"xPaddingMethod":       extraString,
	"uplinkHTTPMethod":     extraString,
	"sessionIDPlacement":   extraString,
	"sessionIDKey":         extraString,
	"seqPlacement":         extraString,
	"seqKey":               extraString,
	"uplinkDataPlacement":  extraString,
	"uplinkDataKey":        extraString,
	"uplinkChunkSize":      extraRange,
	"serverMaxHeaderBytes": extraInt,
	"sessionIDTable":       extraString,
	"sessionIDLength":      extraRange,
	"h2Params":             extraObject,
}

// extraXMUXFields are the XMUX fields of the same revision.
var extraXMUXFields = map[string]extraKind{
	"maxConcurrency":   extraRange,
	"maxConnections":   extraRange,
	"cMaxReuseTimes":   extraRange,
	"hMaxRequestTimes": extraRange,
	"hMaxReusableSecs": extraRange,
	"hKeepAlivePeriod": extraInt,
}

type extraKind int

const (
	extraBool extraKind = iota
	extraString
	extraInt
	extraRange
	extraHeaders
	extraObject
	extraXMUX
)

// Extra is a validated params.extra: the object xray's xhttpSettings takes
// and the warnings about fields this Proxier does not know. Raw is the
// compact JSON used in URIs and storage.
type Extra struct {
	Object   map[string]any
	Raw      string
	Warnings []string
}

// Empty reports whether extra holds no settings.
func (e Extra) Empty() bool { return len(e.Object) == 0 }

// ParseExtra reads params.extra. Blank is absent. Only one JSON object is
// accepted; whitespace is compacted, numbers keep their written form, and
// unknown fields survive with a warning so a newer xray may use them.
func ParseExtra(raw string) (Extra, error) {
	if strings.TrimSpace(raw) == "" {
		return Extra{}, nil
	}
	if len(raw) > MaxExtraBytes {
		return Extra{}, fmt.Errorf("params.extra is %d bytes; the limit is %d", len(raw), MaxExtraBytes)
	}
	if err := rejectDuplicateKeys([]byte(raw)); err != nil {
		return Extra{}, fmt.Errorf("params.extra: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return Extra{}, fmt.Errorf("params.extra is not valid JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Extra{}, errors.New("params.extra must be one JSON object with nothing after it")
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return Extra{}, errors.New("params.extra must be a JSON object")
	}
	var warnings []string
	for _, k := range sortedKeys(obj) {
		if slices.Contains([]string{"host", "path", "mode", "extra"}, k) {
			return Extra{}, fmt.Errorf("params.extra must not set %q: the endpoint's host, path and mode own it", k)
		}
		kind, known := extraKnownFields[k]
		if !known {
			warnings = append(warnings, fmt.Sprintf("params.extra.%s is not a setting of this xray; it is kept but may have no effect", k))
			continue
		}
		w, err := checkExtraValue("params.extra."+k, kind, obj[k])
		if err != nil {
			return Extra{}, err
		}
		warnings = append(warnings, w...)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(raw)); err != nil {
		return Extra{}, fmt.Errorf("params.extra: %w", err)
	}
	return Extra{Object: obj, Raw: buf.String(), Warnings: warnings}, nil
}

func checkExtraValue(name string, kind extraKind, v any) ([]string, error) {
	switch kind {
	case extraBool:
		if _, ok := v.(bool); !ok {
			return nil, fmt.Errorf("%s must be true or false", name)
		}
	case extraString:
		if _, ok := v.(string); !ok {
			return nil, fmt.Errorf("%s must be a string", name)
		}
	case extraInt:
		if !isNumber(v) {
			return nil, fmt.Errorf("%s must be an integer", name)
		}
	case extraRange:
		if !isRange(v) {
			return nil, fmt.Errorf(`%s must be an integer or a range like "100-1000"`, name)
		}
	case extraHeaders:
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s must be an object of header names to values", name)
		}
		for _, k := range sortedKeys(m) {
			if _, ok := m[k].(string); !ok {
				return nil, fmt.Errorf("%s.%s must be a string", name, k)
			}
		}
	case extraObject:
		if _, ok := v.(map[string]any); !ok {
			return nil, fmt.Errorf("%s must be an object", name)
		}
	case extraXMUX:
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s must be an object", name)
		}
		var warnings []string
		for _, k := range sortedKeys(m) {
			k2, known := extraXMUXFields[k]
			if !known {
				warnings = append(warnings, fmt.Sprintf("%s.%s is not a setting of this xray; it is kept but may have no effect", name, k))
				continue
			}
			w, err := checkExtraValue(name+"."+k, k2, m[k])
			if err != nil {
				return nil, err
			}
			warnings = append(warnings, w...)
		}
		return warnings, nil
	}
	return nil, nil
}

func isNumber(v any) bool {
	switch v.(type) {
	case json.Number, float64:
		return true
	}
	return false
}

func isRange(v any) bool {
	if isNumber(v) {
		return true
	}
	s, ok := v.(string)
	if !ok {
		return false
	}
	parts := strings.Split(s, "-")
	if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.Trim(p, "0123456789") != "" {
			return false
		}
	}
	return true
}

// rejectDuplicateKeys walks the token stream so a duplicate in a nested
// object is an error: encoding/json quietly keeps the last one, which would
// make a template's intent ambiguous.
func rejectDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	var walk func() error
	walk = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch d := tok.(type) {
		case json.Delim:
			switch d {
			case '{':
				seen := map[string]bool{}
				for dec.More() {
					kt, err := dec.Token()
					if err != nil {
						return err
					}
					k, ok := kt.(string)
					if !ok {
						return errors.New("an object key is not a string")
					}
					if seen[k] {
						return fmt.Errorf("duplicate key %q", k)
					}
					seen[k] = true
					if err := walk(); err != nil {
						return err
					}
				}
				_, err = dec.Token() // }
				return err
			case '[':
				for dec.More() {
					if err := walk(); err != nil {
						return err
					}
				}
				_, err = dec.Token() // ]
				return err
			}
		}
		return nil
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("more than one JSON value")
		}
		return err
	}
	return nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// extraOf parses an endpoint's extra, returning the zero Extra when absent.
func extraOf(e Endpoint) (Extra, error) { return ParseExtra(e.Params["extra"]) }

// hasSecretExtraKey reports whether masking must hide the value. Header
// names and placements are not secrets; keys and values that carry a secret
// are.
func hasSecretExtraKey(k string) bool {
	switch k {
	case "xPaddingKey", "downloadSettings":
		return true
	}
	return false
}

// maskExtra hides nested secrets while keeping the shape readable. Headers
// values are masked, downloadSettings is replaced whole: it can hold TLS and
// transport secrets.
func maskExtra(raw string) string {
	x, err := ParseExtra(raw)
	if err != nil || x.Empty() {
		return raw
	}
	masked := maskExtraValue(x.Object, "").(map[string]any)
	b, err := json.Marshal(masked)
	if err != nil {
		return Masked
	}
	return string(b)
}

func maskExtraValue(v any, key string) any {
	if hasSecretExtraKey(key) {
		return Masked
	}
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, vv := range t {
			if key == "headers" || k == "headers" {
				if _, ok := vv.(string); ok {
					out[k] = Masked
					continue
				}
			}
			out[k] = maskExtraValue(vv, k)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, vv := range t {
			out[i] = maskExtraValue(vv, key)
		}
		return out
	}
	return v
}

// extraWarnings lists the non-fatal findings of a rendered endpoint's extra.
func extraWarnings(e Endpoint) []string {
	x, err := extraOf(e)
	if err != nil {
		return nil // Check reports it as an error
	}
	return x.Warnings
}

// mergedXHTTPSettings is the xhttpSettings object of the native client
// config: the manifest's host, path and mode, then every extra setting.
func mergedXHTTPSettings(e Endpoint) (map[string]any, error) {
	x, err := extraOf(e)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"path": e.Params["path"], "mode": e.Params["mode"], "host": xhttpHost(e)}
	for k, v := range x.Object {
		if slices.Contains([]string{"host", "path", "mode", "extra"}, k) {
			return nil, fmt.Errorf("params.extra must not set %q", k)
		}
		out[k] = v
	}
	if err := validateXHTTPSettings(out); err != nil {
		return nil, err
	}
	return out, nil
}

// validateXHTTPSettings asks the pinned xray's own xhttpSettings parser to
// check the merged object without dialing anything. The endpoint's own
// structural checks give better messages; this catches the semantic conflicts
// only the core knows (mode/placement combinations, the xmux exclusivity,
// padding rules), so a bad template fails at validation, not in a client.
func validateXHTTPSettings(obj map[string]any) error {
	b, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	var c xconf.SplitHTTPConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return fmt.Errorf("xhttpSettings: %w", err)
	}
	if _, err := c.Build(); err != nil {
		return fmt.Errorf("xhttpSettings: %w", err)
	}
	return nil
}
