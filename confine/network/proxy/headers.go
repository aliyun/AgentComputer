package proxy

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/aliyun/AgentComputer/confine/network/policy"
)

const maxHeaderBytes = 32 << 10

var errInvalidRequest = errors.New("invalid proxy request")

type headerFacts struct {
	method, target, host string
	http                 bool
}

// Only framing facts are interpreted here. net/http remains the message parser.
// In particular, its absolute-form Host replacement must not erase wire evidence.
func readHeader(r *bufio.Reader) ([]byte, headerFacts, error) {
	var raw []byte
	var facts headerFacts
	for {
		line, err := r.ReadSlice('\n')
		if len(raw)+len(line) > maxHeaderBytes {
			return nil, facts, errInvalidRequest
		}
		raw = append(raw, line...)
		if err != nil {
			return nil, facts, err
		}
		if len(raw) == len(line) {
			facts.http = bytes.Contains(line, []byte("HTTP/"))
		}
		if len(line) < 2 || line[len(line)-2] != '\r' || bytes.IndexByte(line[:len(line)-2], '\r') >= 0 {
			return nil, facts, errInvalidRequest
		}
		if bytes.Equal(line, []byte("\r\n")) {
			validated, err := validateHeader(raw)
			return raw, validated, err
		}
	}
}

func validateHeader(raw []byte) (headerFacts, error) {
	var facts headerFacts
	if len(raw) > maxHeaderBytes || !bytes.HasSuffix(raw, []byte("\r\n\r\n")) {
		return facts, errInvalidRequest
	}
	lines := strings.Split(string(raw[:len(raw)-4]), "\r\n")
	facts.http = strings.Contains(lines[0], "HTTP/")
	parts := strings.Split(lines[0], " ")
	if len(parts) != 3 || !token(parts[0]) || parts[1] == "" || (parts[2] != "HTTP/1.0" && parts[2] != "HTTP/1.1") {
		return facts, errInvalidRequest
	}
	for _, c := range []byte(parts[1]) {
		if c <= ' ' || c >= 127 {
			return facts, errInvalidRequest
		}
	}
	facts.method, facts.target = parts[0], parts[1]
	var hosts, lengths, encodings int
	var connection []string
	for _, line := range lines[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok || !token(name) || !headerValue(value) {
			return facts, errInvalidRequest
		}
		value = strings.Trim(value, " \t")
		switch strings.ToLower(name) {
		case "host":
			hosts++
			facts.host = value
		case "content-length":
			lengths++
			if !decimal(value) {
				return facts, errInvalidRequest
			}
			if _, err := strconv.ParseInt(value, 10, 64); err != nil {
				return facts, errInvalidRequest
			}
			if facts.method == "CONNECT" && value != "0" {
				return facts, errInvalidRequest
			}
		case "transfer-encoding":
			encodings++
			if !strings.EqualFold(value, "chunked") || facts.method == "CONNECT" || parts[2] != "HTTP/1.1" {
				return facts, errInvalidRequest
			}
		case "upgrade":
			return facts, errInvalidRequest
		case "connection", "proxy-connection":
			connection = append(connection, strings.Split(value, ",")...)
		case "expect":
			// Forwarding Expect without implementing the downstream 100 handshake
			// can deadlock an upload. Transport handles upstream framing instead.
			if value != "" && (!strings.EqualFold(value, "100-continue") || facts.method == "CONNECT") {
				return facts, errInvalidRequest
			}
		}
	}
	// HTTP/1.0 CONNECT may omit Host, leaving the target as the sole authority.
	hostlessConnect := facts.method == "CONNECT" && parts[2] == "HTTP/1.0" && hosts == 0
	if (!hostlessConnect && (hosts != 1 || facts.host == "")) || lengths > 1 || encodings > 1 || (lengths != 0 && encodings != 0) {
		return facts, errInvalidRequest
	}
	for _, field := range connection {
		field = strings.ToLower(strings.Trim(field, " \t"))
		if !token(field) || field == "upgrade" || field == "host" || field == "content-length" || field == "transfer-encoding" || field == "expect" {
			return facts, errInvalidRequest
		}
	}
	return facts, nil
}

func token(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range []byte(s) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			continue
		}
		return false
	}
	return true
}

func decimal(s string) bool {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for _, c := range []byte(s) {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func headerValue(s string) bool {
	for _, c := range []byte(s) {
		if (c < 32 && c != '\t') || c == 127 {
			return false
		}
	}
	return true
}

func parseRequest(raw []byte, input *bufio.Reader, facts headerFacts) (*http.Request, *bufio.Reader, string, error) {
	reader := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(raw), input), maxHeaderBytes)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return nil, reader, "", errInvalidRequest
	}
	if req.Method != facts.method || req.RequestURI != facts.target || req.ProtoMajor != 1 || req.ProtoMinor > 1 {
		return nil, reader, "", errInvalidRequest
	}
	target := facts.target
	defaultPort, requirePort := 80, false
	if req.Method == "CONNECT" {
		defaultPort, requirePort = 0, true
		if req.URL.Scheme != "" || req.URL.User != nil || req.URL.Host != target || req.URL.Path != "" {
			return nil, reader, "", errInvalidRequest
		}
	} else {
		if !strings.HasPrefix(target, "http://") || req.URL.Scheme != "http" || req.URL.Opaque != "" || req.URL.User != nil || req.URL.Fragment != "" || strings.Contains(target, "#") {
			return nil, reader, "", errInvalidRequest
		}
		target = strings.TrimPrefix(target, "http://")
		if i := strings.IndexAny(target, "/?#"); i >= 0 {
			target = target[:i]
		}
		if target != req.URL.Host {
			return nil, reader, "", errInvalidRequest
		}
	}
	host, port, err := policy.ParseAuthority(target, defaultPort, requirePort)
	if err != nil {
		return nil, reader, "", errInvalidRequest
	}
	if facts.host != "" {
		wireHost, wirePort, err := policy.ParseAuthority(facts.host, defaultPort, requirePort)
		if err != nil || host != wireHost || port != wirePort {
			return nil, reader, "", errInvalidRequest
		}
	}
	authority := net.JoinHostPort(host, strconv.Itoa(port))
	req.Host = authority
	return req, reader, authority, nil
}

var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "TE", "Trailer",
	"Transfer-Encoding", "Upgrade", "Proxy-Authorization", "Proxy-Authenticate", "Proxy-Authentication-Info",
}

func stripHeaders(h http.Header) {
	for _, name := range []string{"Connection", "Proxy-Connection"} {
		for _, value := range h.Values(name) {
			for _, nominated := range strings.Split(value, ",") {
				h.Del(strings.TrimSpace(nominated))
			}
		}
	}
	for _, name := range hopHeaders {
		h.Del(name)
	}
}
