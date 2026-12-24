package httpapi

import (
	"strconv"
	"strings"
)

// NegotiateEncoding selects the preferred supported response content encoding
// ("br", "gzip", or "") from Accept-Encoding header values according to RFC
// quality-value rules, favoring Brotli on ties.
func NegotiateEncoding(values []string) string {
	if len(values) == 0 {
		return ""
	}
	// Zero-allocation fast path for the overwhelming majority of browser headers
	// (no q-values, simple comma-separated token lists).
	if len(values) == 1 && !strings.ContainsRune(values[0], ';') {
		hasGzip := false
		hasStar := false
		raw := values[0]
		for len(raw) > 0 {
			var tok string
			if idx := strings.IndexByte(raw, ','); idx >= 0 {
				tok = raw[:idx]
				raw = raw[idx+1:]
			} else {
				tok = raw
				raw = ""
			}
			tok = strings.TrimSpace(tok)
			if strings.EqualFold(tok, "br") {
				return "br"
			}
			if strings.EqualFold(tok, "gzip") {
				hasGzip = true
			} else if tok == "*" {
				hasStar = true
			}
		}
		if hasStar {
			return "br"
		}
		if hasGzip {
			return "gzip"
		}
		return ""
	}
	qualities := make(map[string]float64)
	specified := make(map[string]bool)
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			parts := strings.Split(item, ";")
			name := strings.ToLower(strings.TrimSpace(parts[0]))
			if name == "" {
				continue
			}
			quality := 1.0
			for _, parameter := range parts[1:] {
				key, raw, found := strings.Cut(strings.TrimSpace(parameter), "=")
				if !found || !strings.EqualFold(strings.TrimSpace(key), "q") {
					continue
				}
				parsed, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
				if err != nil || parsed < 0 || parsed > 1 {
					quality = 0
				} else {
					quality = parsed
				}
			}
			if !specified[name] || quality > qualities[name] {
				qualities[name] = quality
				specified[name] = true
			}
		}
	}
	qualityFor := func(name string) float64 {
		if specified[name] {
			return qualities[name]
		}
		if specified["*"] {
			return qualities["*"]
		}
		return 0
	}
	brotliQuality := qualityFor("br")
	gzipQuality := qualityFor("gzip")
	if brotliQuality <= 0 && gzipQuality <= 0 {
		return ""
	}
	if brotliQuality >= gzipQuality {
		return "br"
	}
	return "gzip"
}
