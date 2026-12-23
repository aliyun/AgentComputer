package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aliyun/AgentComputer/confine/network/policy"
)

func TestAuthorityUsesOriginalHost(t *testing.T) {
	raw := "GET http://allowed.example/ HTTP/1.1\r\nHost: denied.example\r\n\r\n"
	standard, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
	if err != nil || standard.Host != "allowed.example" {
		t.Fatalf("standard parser regression fixture: %v, %v", standard, err)
	}
	facts, err := validateHeader([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := parseRequest([]byte(raw), bufio.NewReader(strings.NewReader("")), facts); err == nil {
		t.Fatal("original Host mismatch was erased")
	}
}

func TestStrictRequestRejections(t *testing.T) {
	var dials atomic.Int32
	s, endpoint := startProxy(t, func(ctx context.Context, network, target string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("must not dial")
	})
	cases := map[string]string{
		"missing host":        "GET http://example.com/ HTTP/1.1\r\n\r\n",
		"duplicate host":      "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nhOsT: example.com\r\n\r\n",
		"host mismatch":       "GET http://example.com/ HTTP/1.1\r\nHost: other.example\r\n\r\n",
		"port mismatch":       "GET http://example.com:81/ HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"origin form":         "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"https absolute":      "GET https://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"userinfo":            "GET http://u:p@example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"fragment":            "GET http://example.com/#secret HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"encoded host":        "GET http://%65xample.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"ip":                  "GET http://127.0.0.1/ HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n",
		"integer ip":          "GET http://2130706433/ HTTP/1.1\r\nHost: 2130706433\r\n\r\n",
		"abbreviated ip":      "GET http://127.1/ HTTP/1.1\r\nHost: 127.1\r\n\r\n",
		"ipv6":                "GET http://[::1]/ HTTP/1.1\r\nHost: [::1]\r\n\r\n",
		"mapped ipv6":         "CONNECT [::ffff:127.0.0.1]:443 HTTP/1.1\r\nHost: [::ffff:127.0.0.1]:443\r\n\r\n",
		"bad port":            "GET http://example.com:+80/ HTTP/1.1\r\nHost: example.com:+80\r\n\r\n",
		"noncanonical port":   "GET http://example.com:080/ HTTP/1.1\r\nHost: example.com:080\r\n\r\n",
		"http2":               "GET http://example.com/ HTTP/2.0\r\nHost: example.com\r\n\r\n",
		"clte":                "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0\r\nTransfer-Encoding: chunked\r\n\r\n",
		"duplicate cl":        "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0\r\nContent-Length: 0\r\n\r\n",
		"conflicting cl":      "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 1\r\nContent-Length: 2\r\n\r\n",
		"list cl":             "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0, 0\r\n\r\n",
		"signed cl":           "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: +1\r\n\r\n",
		"overflow cl":         "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 9223372036854775808\r\n\r\n",
		"leading zero cl":     "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 01\r\n\r\n",
		"duplicate te":        "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\nTransfer-Encoding: chunked\r\n\r\n",
		"te list":             "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: gzip, chunked\r\n\r\n",
		"te http10":           "POST http://example.com/ HTTP/1.0\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n",
		"obs fold":            "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n X-Fold: secret\r\n\r\n",
		"space before colon":  "GET http://example.com/ HTTP/1.1\r\nHost : example.com\r\n\r\n",
		"bare lf":             "GET http://example.com/ HTTP/1.1\nHost: example.com\n\n",
		"embedded cr":         "GET http://example.com/ HTTP/1.1\r\nHost: example.com\rX: y\r\n\r\n",
		"control":             "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nX: a\x00b\r\n\r\n",
		"upgrade":             "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nUpgrade: websocket\r\n\r\n",
		"upgrade connection":  "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: upgrade\r\n\r\n",
		"hop host":            "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: Host\r\n\r\n",
		"hop framing":         "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: Content-Length\r\n\r\n",
		"connect no port":     "CONNECT example.com HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"connect host port":   "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com\r\n\r\n",
		"connect mismatch":    "CONNECT example.com:443 HTTP/1.1\r\nHost: other.example:443\r\n\r\n",
		"connect11 no host":   "CONNECT example.com:443 HTTP/1.1\r\n\r\n",
		"http10 no host":      "GET http://example.com/ HTTP/1.0\r\n\r\n",
		"connect10 empty":     "CONNECT example.com:443 HTTP/1.0\r\nHost:\r\n\r\n",
		"connect10 mismatch":  "CONNECT example.com:443 HTTP/1.0\r\nHost: other.example:443\r\n\r\n",
		"connect10 duplicate": "CONNECT example.com:443 HTTP/1.0\r\nHost: example.com:443\r\nHost: example.com:443\r\n\r\n",
		"connect10 ip":        "CONNECT 127.0.0.1:443 HTTP/1.0\r\n\r\n",
		"connect10 no port":   "CONNECT example.com HTTP/1.0\r\n\r\n",
		"connect10 body":      "CONNECT example.com:443 HTTP/1.0\r\nContent-Length: 1\r\n\r\nx",
		"connect path":        "CONNECT example.com:443/path HTTP/1.1\r\nHost: example.com:443\r\n\r\n",
		"connect body":        "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nContent-Length: 1\r\n\r\nx",
		"expect unsupported":  "POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nExpect: something\r\n\r\n",
		"oversize":            "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nX: " + strings.Repeat("x", maxHeaderBytes) + "\r\n\r\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			conn := proxyConn(t, endpoint)
			defer conn.Close()
			_, _ = io.WriteString(conn, raw)
			response := readResponse(t, bufio.NewReader(conn), "GET")
			defer response.Body.Close()
			if response.StatusCode != 400 || response.Header.Get(errorHeader) != "invalid_request" {
				t.Fatalf("rejection: %d %v", response.StatusCode, response.Header)
			}
		})
	}
	// Join handlers before inspecting the dependency counter.
	_ = s.Close()
	if dials.Load() != 0 {
		t.Fatalf("invalid requests reached dialer: %d", dials.Load())
	}
}

func TestNonHTTPClosedWithoutResponse(t *testing.T) {
	_, endpoint := startProxy(t, nil)
	conn := proxyConn(t, endpoint)
	defer conn.Close()
	_, _ = io.WriteString(conn, "\x05\x01\x00\n")
	data, _ := io.ReadAll(conn)
	if len(data) != 0 {
		t.Fatalf("non-HTTP response: %q", data)
	}
}

func TestHeaderSizeBoundary(t *testing.T) {
	prefix := "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nX: "
	raw := prefix + strings.Repeat("a", maxHeaderBytes-len(prefix)-4) + "\r\n\r\n"
	if _, _, err := readHeader(bufio.NewReaderSize(strings.NewReader(raw), maxHeaderBytes)); err != nil {
		t.Fatalf("exact limit: %v", err)
	}
	if _, _, err := readHeader(bufio.NewReaderSize(strings.NewReader(raw+"x"), maxHeaderBytes)); err != nil {
		t.Fatalf("bytes beyond header belong to next stage: %v", err)
	}
	tooLarge := prefix + strings.Repeat("a", maxHeaderBytes-len(prefix)-3) + "\r\n\r\n"
	if _, _, err := readHeader(bufio.NewReaderSize(strings.NewReader(tooLarge), maxHeaderBytes)); err == nil {
		t.Fatal("oversize accepted")
	}
}

func FuzzStrictHeader(f *testing.F) {
	for _, seed := range []string{
		"GET http://example.com/a?q=1 HTTP/1.1\r\nHost: EXAMPLE.COM.:80\r\n\r\n",
		"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\ntunnel",
		"CONNECT example.com:443 HTTP/1.0\r\n\r\ntunnel",
		"CONNECT example.com:443 HTTP/1.0\r\nHost: other.example:443\r\n\r\n",
		"POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
		"GET http://example.com/ HTTP/1.1\r\nHost: other.example\r\n\r\n",
		"GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n Host: evil.example\r\n\r\n",
		"POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 1\r\nTransfer-Encoding: chunked\r\n\r\n",
		"GET http://[::1]/ HTTP/1.1\r\nHost: [::1]\r\n\r\n",
		"GET http://xn--bcher-kva.example/ HTTP/1.1\r\nHost: xn--bcher-kva.example\r\n\r\n",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxHeaderBytes+128 {
			return
		}
		input := bufio.NewReaderSize(bytes.NewReader(data), maxHeaderBytes)
		raw, facts, err := readHeader(input)
		if err != nil {
			return
		}
		if len(raw) > maxHeaderBytes || bytes.Contains(raw, []byte("\n ")) || bytes.Contains(raw, []byte("\n\t")) {
			t.Fatal("unsafe raw header accepted")
		}
		req, reader, authority, err := parseRequest(raw, input, facts)
		if err != nil {
			return
		}
		port, required := 80, false
		if req.Method == "CONNECT" {
			port, required = 0, true
		}
		wireAuthority := facts.host
		if wireAuthority == "" {
			if req.Method != "CONNECT" || req.Proto != "HTTP/1.0" {
				t.Fatal("Host omitted outside HTTP/1.0 CONNECT")
			}
			wireAuthority = facts.target
		}
		host, effective, err := policy.ParseAuthority(wireAuthority, port, required)
		if err != nil || req.Host != authority {
			t.Fatalf("wire authority lost: %v", err)
		}
		actualHost, actualPort, err := policy.ParseAuthority(authority, 0, true)
		if err != nil || actualHost != host || actualPort != effective {
			t.Fatal("authority mismatch")
		}
		if req.Method == "CONNECT" {
			remaining, err := io.ReadAll(reader)
			if err != nil || !bytes.Equal(remaining, data[len(raw):]) {
				t.Fatal("CONNECT read-ahead lost")
			}
		}
	})
}
