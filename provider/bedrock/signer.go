package bedrock

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	serviceName = "bedrock"
	algorithm   = "AWS4-HMAC-SHA256"
)

// signRequest signs an http.Request with AWS SigV4 for the Bedrock service.
func signRequest(req *http.Request, body []byte, accessKey, secretKey, sessionToken, region string) error {
	return signRequestAt(req, body, accessKey, secretKey, sessionToken, region, time.Now().UTC())
}

func signRequestAt(req *http.Request, body []byte, accessKey, secretKey, sessionToken, region string, now time.Time) error {
	t := now.UTC()
	dateStamp := t.Format("20060102")
	amzDate := t.Format("20060102T150405Z")

	// Set headers that must be included in the signature before canonicalizing.
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Amz-Date", amzDate)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}
	req.Header.Del("Authorization")

	// Preserve SigV4 wire escaping for characters (such as ':' in model IDs)
	// that Go's default path escaper leaves literal. RawPath governs the wire
	// path, while canonicalURI double-encodes it per non-S3 SigV4 rules.
	if req.URL != nil && req.URL.RawPath == "" && req.URL.Path != "" {
		if wire := awsPathEncode(req.URL.Path); wire != req.URL.EscapedPath() {
			req.URL.RawPath = wire
		}
	}

	// Canonical request
	canonicalHeaders, signedHeaders := canonicalHeaderString(req, amzDate, sessionToken)
	canonicalReq := buildCanonicalRequest(req, body, canonicalHeaders, signedHeaders)

	// String to sign
	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, serviceName)
	stringToSign := fmt.Sprintf("%s\n%s\n%s\n%s",
		algorithm,
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalReq)),
	)

	// Signing key
	signingKey := deriveSigningKey(secretKey, dateStamp, region, serviceName)
	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))

	// Authorization header
	authHeader := fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		algorithm, accessKey, credentialScope, signedHeaders, signature,
	)
	req.Header.Set("Authorization", authHeader)

	return nil
}

func buildCanonicalRequest(req *http.Request, body []byte, canonicalHeaders, signedHeaders string) string {
	return fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s",
		req.Method,
		canonicalURI(req.URL.EscapedPath()),
		canonicalQuery(req.URL.RawQuery),
		canonicalHeaders,
		signedHeaders,
		sha256Hex(body),
	)
}

// awsEncode applies RFC 3986 percent-encoding as required by AWS SigV4:
// unreserved characters (A-Z a-z 0-9 - _ . ~) remain literal; all others
// become uppercase %XX hex escapes.
func awsEncode(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0F])
		}
	}
	return b.String()
}

// canonicalURI encodes each path segment per SigV4 rules while keeping '/'
// separators. Passing req.URL.EscapedPath() produces the double-encoded form
// required by non-S3 services (e.g. ':' on the wire as %3A becomes %253A).

// awsPathEncode percent-encodes each path segment per RFC 3986 while keeping
// '/' separators. Unlike Go's default path escaping, it encodes ':' as %3A.
func awsPathEncode(path string) string {
	if path == "" {
		return "/"
	}
	segments := strings.Split(path, "/")
	for i, seg := range segments {
		segments[i] = awsEncode(seg)
	}
	return strings.Join(segments, "/")
}

func canonicalURI(path string) string {
	if path == "" {
		return "/"
	}
	segments := strings.Split(path, "/")
	for i, seg := range segments {
		segments[i] = awsEncode(seg)
	}
	return strings.Join(segments, "/")
}

func canonicalQuery(query string) string {
	if query == "" {
		return ""
	}
	type pair struct{ k, v string }
	parts := strings.Split(query, "&")
	pairs := make([]pair, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		rawK, rawV, _ := strings.Cut(part, "=")
		k, err := url.QueryUnescape(rawK)
		if err != nil {
			k = rawK
		}
		v, err := url.QueryUnescape(rawV)
		if err != nil {
			v = rawV
		}
		pairs = append(pairs, pair{k: awsEncode(k), v: awsEncode(v)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	encoded := make([]string, len(pairs))
	for i, p := range pairs {
		encoded[i] = p.k + "=" + p.v
	}
	return strings.Join(encoded, "&")
}

func canonicalHeaderString(req *http.Request, amzDate, sessionToken string) (string, string) {
	lower := make(map[string][]string, len(req.Header)+3)
	for k, vals := range req.Header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "authorization" {
			continue
		}
		lower[lk] = append(lower[lk], vals...)
	}

	host := req.Host
	if host == "" && req.URL != nil {
		host = req.URL.Host
	}
	lower["host"] = []string{host}
	lower["x-amz-date"] = []string{amzDate}
	if sessionToken != "" {
		lower["x-amz-security-token"] = []string{sessionToken}
	}

	keys := make([]string, 0, len(lower))
	for k := range lower {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		vals := make([]string, len(lower[k]))
		for i, v := range lower[k] {
			vals[i] = strings.Join(strings.Fields(v), " ")
		}
		b.WriteString(k)
		b.WriteString(":")
		b.WriteString(strings.Join(vals, ","))
		b.WriteString("\n")
	}
	return b.String(), strings.Join(keys, ";")
}

func deriveSigningKey(secret, date, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(date))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// signedDo sends a request with SigV4 signing applied.
func signedDo(req *http.Request, body []byte, accessKey, secretKey, sessionToken, region string, client *http.Client) (*http.Response, error) {
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	if err := signRequest(req, body, accessKey, secretKey, sessionToken, region); err != nil {
		return nil, fmt.Errorf("sign request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	return resp, nil
}
