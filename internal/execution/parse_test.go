package execution

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStrictRequests(t *testing.T) {
	valid := `{"apiVersion":2,"command":"printf ok","spec":{"type":"local-restricted"}}`
	if _, e := Parse([]byte(valid), "shell"); e != nil {
		t.Fatal(e)
	}
	cases := []string{
		`{"apiVersion":2.0,"command":"ok","spec":{"type":"local-restricted"}}`,
		`{"apiVersion":2e0,"command":"ok","spec":{"type":"local-restricted"}}`,
		`{"apiVersion":2,"apiVersion":2,"command":"ok","spec":{"type":"local-restricted"}}`,
		strings.Replace(valid, `"apiVersion"`, `"ApiVersion"`, 1),
		strings.Replace(valid, `"spec":{"type":"local-restricted"}`, `"spec":null`, 1),
		strings.Replace(valid, `"type":"local-restricted"`, `"type":"local-restricted","Type":"local-restricted"`, 1),
		strings.Replace(valid, `"type":"local-restricted"`, `"type":"local-restricted","filesystem":{"readOnly":null}`, 1),
		strings.Replace(valid, `"type":"local-restricted"`, `"type":"local-restricted","filesystem":{"readOnly":[],"readOnly":[]}`, 1),
		strings.Replace(valid, `"type":"local-restricted"`, `"type":"local-restricted","network":{"mode":"share","policy":{}}`, 1),
		strings.Replace(valid, `"type":"local-restricted"`, `"type":"local-restricted","network":{"mode":"restricted","policy":{"version":1,"allow":[{"host":"example.com","ports":[443.0]}]}}`, 1),
		strings.Replace(valid, `"type":"local-restricted"`, `"type":"local-restricted","network":{"mode":"restricted","policy":{"version":1,"allow":[{"host":"example.com"}]}}`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"\ud800"`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"\udc00"`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"\u0000"`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"ok","cwd":null`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"ok","env":{"A":null}`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"ok","env":{"A":"x","A":"y"}`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"ok","executionTimeout":true`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"ok","executionTimeout":601`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"ok","cwd":"C:\\tmp"`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"ok","timeout":1`, 1),
		strings.Replace(valid, `"command":"printf ok"`, `"command":"ok","code":"x"`, 1),
		valid + ` {}`, valid + ` null`,
	}
	cases = append(cases, string(append([]byte(valid[:20]), 0xff)))
	for _, body := range cases {
		if _, e := Parse([]byte(body), "shell"); e == nil {
			t.Errorf("invalid fixture accepted: %q", body)
		}
	}
	code := `{"apiVersion":2,"code":"print(1)","language":"python","spec":{"type":"local-restricted"}}`
	if _, e := Parse([]byte(code), "code"); e != nil {
		t.Fatal(e)
	}
	for _, key := range []string{`"language":"python",`, `"spec":{"type":"local-restricted"}`} {
		body := strings.Replace(code, key, strings.TrimSuffix(key, ",")+`,"extra":null`, 1)
		if _, e := Parse([]byte(body), "code"); e == nil {
			t.Fatal("unknown field accepted")
		}
	}
}
func TestMediaAndActualSize(t *testing.T) {
	body := `{"apiVersion":2,"command":"x","spec":{"type":"local-restricted"}}`
	for _, tc := range []struct {
		media, encoding string
		body            string
		status          int
	}{{"text/plain", "", body, 415}, {"application/json", "gzip", body, 415}, {"application/json; charset=utf-8", "", body, 0}, {"application/json", "", strings.Repeat(" ", BodyLimit+1), 413}, {"application/json", "", strings.Replace(body, `"x"`, `"`+strings.Repeat("x", SourceLimit+1)+`"`, 1), 413}} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", tc.media)
		r.Header.Set("Content-Encoding", tc.encoding)
		r.ContentLength = 1
		_, e := ParseHTTP(r, "shell")
		if tc.status == 0 {
			if e != nil {
				t.Fatal(e)
			}
		} else if e == nil || e.HTTPStatus != tc.status {
			t.Fatalf("wanted %d got %v", tc.status, e)
		}
	}
}
func TestEnvironmentAndSinglePolicy(t *testing.T) {
	for _, name := range append(append([]string{}, ReservedNames...), "LD_PRELOAD", "DYLD_LIBRARY_PATH") {
		body := `{"apiVersion":2,"command":"x","env":{"` + name + `":"value"},"spec":{"type":"local-restricted"}}`
		if _, e := Parse([]byte(body), "shell"); e == nil {
			t.Fatalf("reserved %s accepted", name)
		}
	}
	body := `{"apiVersion":2,"command":"x","env":{"http_Proxy":"literal\n$(false)","A":""},"spec":{"type":"local-restricted","network":{"mode":"restricted","policy":{"version":1,"allow":[{"host":"EXAMPLE.COM","ports":null}]}}}}`
	r, e := Parse([]byte(body), "shell")
	if e != nil {
		t.Fatal(e)
	}
	if r.Network.Policy.Allow[0].Host != "example.com" || r.Network.Policy.Allow[0].Ports != nil || r.Network.Policy.DefaultAction != "deny" {
		t.Fatal("policy not normalized")
	}
	if r.Env["http_Proxy"] != "literal\n$(false)" {
		t.Fatal("env not literal")
	}
	if _, e := Parse(bytes.Repeat([]byte("x"), BodyLimit+1), "shell"); e == nil || e.HTTPStatus != 413 {
		t.Fatal("size limit missing")
	}
}
