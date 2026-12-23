package proxy

import (
	"bufio"
	"bytes"
	"errors"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
)

// net/http removes the entire response Connection field when it contains close,
// including its other nominated fields. Capture bounded wire facts first so
// those fields cannot accidentally become end-to-end headers after parsing.
// The unchanged message is still interpreted and framed by Transport.
type responseConn struct {
	net.Conn
	reader  *bufio.Reader
	pending []byte
	final   bool
	interim int
	op      *operation
}

func (c *responseConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(c.pending) == 0 && !c.final {
		raw, header, status, err := captureResponseHeader(c.reader)
		if err != nil {
			return 0, err
		}
		c.pending = raw
		if status >= 100 && status < 200 && status != http.StatusSwitchingProtocols {
			c.interim++
			if c.interim > 16 {
				return 0, errInvalidResponse
			}
		} else {
			c.final = true
			c.op.mu.Lock()
			c.op.responseHop = nominatedHeaders(header)
			c.op.mu.Unlock()
		}
	}
	if len(c.pending) != 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		return n, nil
	}
	return c.reader.Read(p)
}

var errInvalidResponse = errors.New("invalid upstream response")

func captureResponseHeader(reader *bufio.Reader) ([]byte, http.Header, int, error) {
	var raw []byte
	for {
		line, err := reader.ReadSlice('\n')
		if len(raw)+len(line) > maxHeaderBytes {
			return nil, nil, 0, errInvalidResponse
		}
		raw = append(raw, line...)
		if err != nil {
			return nil, nil, 0, err
		}
		if len(line) < 2 || line[len(line)-2] != '\r' || bytes.IndexByte(line[:len(line)-2], '\r') >= 0 {
			return nil, nil, 0, errInvalidResponse
		}
		if bytes.Equal(line, []byte("\r\n")) {
			break
		}
	}
	first, fields, ok := bytes.Cut(raw, []byte("\r\n"))
	if !ok {
		return nil, nil, 0, errInvalidResponse
	}
	parts := strings.SplitN(string(first), " ", 3)
	if len(parts) < 2 || (parts[0] != "HTTP/1.0" && parts[0] != "HTTP/1.1") || len(parts[1]) != 3 || !decimal(parts[1]) {
		return nil, nil, 0, errInvalidResponse
	}
	status, err := strconv.Atoi(parts[1])
	if err != nil || status < 100 {
		return nil, nil, 0, errInvalidResponse
	}
	header, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(fields))).ReadMIMEHeader()
	if err != nil {
		return nil, nil, 0, errInvalidResponse
	}
	return raw, http.Header(header), status, nil
}

func nominatedHeaders(header http.Header) []string {
	var result []string
	for _, key := range []string{"Connection", "Proxy-Connection"} {
		for _, value := range header.Values(key) {
			for _, name := range strings.Split(value, ",") {
				result = append(result, strings.TrimSpace(name))
			}
		}
	}
	return result
}
