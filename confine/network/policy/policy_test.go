package policy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func mustParse(t *testing.T, data string) *Policy {
	t.Helper()
	p, err := Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStrictObject(t *testing.T) {
	invalid := []string{
		``, `null`, `[]`, `1`, `"object"`, `{"a":1,"a":2}`,
		`{"a":1,"\u0061":2}`, `{"A":1}`, `{"unknown":1}`,
		`{"a":1} {}`, `{"a":1} null`, `{"a":1} garbage`,
		`{"a":{"x":1,"x":2}}`, `{"a":[{"x":1,"\u0078":2}]}`,
		`{"a":"\ud800"}`, `{"a":"\udfff"}`, `{"a":"\ud800\u0041"}`,
		`{"a":"\ud800\ud800"}`, `{"a":"\ud83d\ude00\udfff"}`,
		`{"a":NaN}`, `{"a":1,}`, `{"a":01}`, `{"a":+1}`, `{"a":1e}`,
		`{"a":"\uXXXX"}`, `{"a":"\u000"}`, `{"a":"\`,
		"{\"a\":\"\xff\"}", strings.Repeat(" ", MaxPolicyBytes+1),
		`{"a":` + strings.Repeat("[", 66) + `0` + strings.Repeat("]", 66) + `}`,
	}
	for _, data := range invalid {
		if _, err := StrictObject([]byte(data), []string{"a"}); err == nil {
			t.Errorf("accepted invalid object %q", data)
		}
	}
	for _, data := range []string{`{}`, `{"a":null}`, `{"a":"\ud83d\ude00"}`, `{"a":"\\ud800"}`, `{"a":"字"}`, `{"a":[1,{"x":true}]}`} {
		if _, err := StrictObject([]byte(data), []string{"a"}); err != nil {
			t.Errorf("rejected valid object %q: %v", data, err)
		}
	}
	if _, err := StrictObject([]byte(`{"Networks":"restricted","ReadonlyPaths":[]}`), []string{"Networks", "ReadonlyPaths"}); err != nil {
		t.Fatal(err)
	}
}

func TestParseStrictPolicy(t *testing.T) {
	invalid := []string{
		`{}`, `null`, `{"Version":1}`, `{"version":2}`, `{"version":0}`,
		`{"version":-1}`, `{"version":1.0}`, `{"version":1e0}`, `{"version":"1"}`, `{"version":true}`, `{"version":null}`,
		`{"version":1,"version":1}`, `{"version":1,"VERSION":1}`, `{"version":1,"unknown":[]}`,
		`{"version":1,"defaultAction":null}`, `{"version":1,"defaultAction":"ALLOW"}`, `{"version":1,"defaultAction":true}`,
		`{"version":1,"allow":null}`, `{"version":1,"deny":null}`, `{"version":1,"denyCidrs":null}`,
		`{"version":1,"allow":{}}`, `{"version":1,"allow":[null]}`,
		`{"version":1,"allow":[{"host":"example.com"}]}`,
		`{"version":1,"allow":[{"ports":null}]}`,
		`{"version":1,"allow":[{"host":null,"ports":null}]}`,
		`{"version":1,"allow":[{"host":"example.com","Host":"other.com","ports":null}]}`,
		`{"version":1,"allow":[{"host":"example.com","ports":null,"ports":[443]}]}`,
		`{"version":1,"allow":[{"host":"example.com","ports":null,"extra":1}]}`,
		`{"version":1,"denyCidrs":[null]}`, `{"version":1,"denyCidrs":[1]}`,
	}
	for _, ports := range []string{`[]`, `[0]`, `[-1]`, `[65536]`, `[1.0]`, `[1e0]`, `[true]`, `[null]`, `["443"]`, `[443,443]`, `[9999999999999999999999]`, `{}`, `true`} {
		invalid = append(invalid, fmt.Sprintf(`{"version":1,"allow":[{"host":"example.com","ports":%s}]}`, ports))
	}
	for _, host := range []string{"*", "ex*ample.com", "foo.*.com", "*.*.com", "*.127.1", "*.com..", "127.1", "xn--a.com", "bücher.de"} {
		invalid = append(invalid, fmt.Sprintf(`{"version":1,"allow":[{"host":%q,"ports":null}]}`, host))
	}
	for _, cidr := range []string{"192.168.1.1/24", "10.0.0.0/08", "010.0.0.0/8", "192.168.0.0", "2001:DB8::/32", "2001:db8:0::/32", "2001:db8::1/32", "fe80::%eth0/64", "::ffff:8.8.8.0/120", "1.1.1.0/33", " 10.0.0.0/8"} {
		invalid = append(invalid, fmt.Sprintf(`{"version":1,"denyCidrs":[%q]}`, cidr))
	}
	for _, data := range invalid {
		if p, err := Parse([]byte(data)); err == nil || p != nil {
			t.Errorf("accepted invalid policy %s", data)
		}
	}
	for _, data := range []string{
		`{"version":1}`, `{"version":1,"allow":[],"deny":[],"denyCidrs":[]}`,
		`{"version":1,"allow":[{"host":"EXAMPLE.com.","ports":[1,65535]}]}`,
		`{"version":1,"allow":[{"host":"*.com","ports":null}]}`,
		`{"version":1,"denyCidrs":["0.0.0.0/0","::/0","8.8.8.0/24","2001:db8::/32"]}`,
	} {
		mustParse(t, data)
	}
}

func TestPolicyQuotas(t *testing.T) {
	r := `{"host":"example.com","ports":null}`
	list := func(n int) string { return "[" + strings.TrimSuffix(strings.Repeat(r+",", n), ",") + "]" }
	mustParse(t, `{"version":1,"allow":`+list(128)+`,"deny":`+list(128)+`}`)
	for _, data := range []string{
		`{"version":1,"allow":` + list(257) + `}`,
		`{"version":1,"allow":` + list(129) + `,"deny":` + list(128) + `}`,
	} {
		if _, err := Parse([]byte(data)); err == nil {
			t.Fatal("accepted excessive rules")
		}
	}
	for _, n := range []int{32, 33} {
		ports := make([]int, n)
		for i := range ports {
			ports[i] = i + 1
		}
		raw, _ := json.Marshal(ports)
		_, err := Parse([]byte(fmt.Sprintf(`{"version":1,"allow":[{"host":"example.com","ports":%s}]}`, raw)))
		if (err == nil) != (n == 32) {
			t.Fatalf("ports limit %d: %v", n, err)
		}
	}
	for _, n := range []int{256, 257} {
		cidrs := make([]string, n)
		for i := range cidrs {
			cidrs[i] = "8.8.8.0/24"
		}
		raw, _ := json.Marshal(cidrs)
		_, err := Parse([]byte(fmt.Sprintf(`{"version":1,"denyCidrs":%s}`, raw)))
		if (err == nil) != (n == 256) {
			t.Fatalf("cidr limit %d: %v", n, err)
		}
	}
	base := []byte(`{"version":1}`)
	mustParse(t, string(append(base, bytes.Repeat([]byte(" "), MaxPolicyBytes-len(base))...)))
	if _, err := Parse(append(base, bytes.Repeat([]byte(" "), MaxPolicyBytes-len(base)+1)...)); err == nil {
		t.Fatal("accepted oversized policy")
	}
}

func TestEvaluate(t *testing.T) {
	for _, action := range []string{"deny", "allow"} {
		p := mustParse(t, fmt.Sprintf(`{"version":1,"defaultAction":%q,"allow":[{"host":"api.example.com","ports":[443]},{"host":"files.example.com","ports":[8080]},{"host":"*.packages.example.com","ports":[443]}],"deny":[{"host":"blocked.packages.example.com","ports":null},{"host":"files.example.com","ports":[9090]}]}`, action))
		cases := []struct {
			host string
			port int
			want bool
		}{
			{"API.Example.Com.", 443, true}, {"api.example.com", 8443, action == "allow"},
			{"files.example.com", 8080, true}, {"files.example.com", 9090, false},
			{"files.example.com", 80, action == "allow"}, {"cdn.packages.example.com", 443, true},
			{"a.b.packages.example.com", 443, true}, {"blocked.packages.example.com", 443, false},
			{"blocked.packages.example.com", 80, false}, {"packages.example.com", 443, action == "allow"},
			{"badpackages.example.com", 443, action == "allow"}, {"other.example.com", 443, action == "allow"},
			{"127.1", 443, false}, {"example.com", 0, false}, {"example.com", 65536, false},
		}
		for _, c := range cases {
			if got := Evaluate([]*Policy{p}, c.host, c.port); got != c.want {
				t.Errorf("%s %s:%d: got %v want %v", action, c.host, c.port, got, c.want)
			}
		}
	}
	allow := mustParse(t, `{"version":1,"defaultAction":"allow","allow":[{"host":"example.com","ports":null}],"deny":[{"host":"example.com","ports":[443]}]}`)
	deny := mustParse(t, `{"version":1}`)
	limited := mustParse(t, `{"version":1,"allow":[{"host":"example.com","ports":[80]}]}`)
	for _, layers := range [][]*Policy{nil, {}, {nil}, {allow, nil}, {allow, deny}, {deny, allow}, {new(Policy)}} {
		if Evaluate(layers, "example.com", 80) {
			t.Fatal("missing or denying layer allowed")
		}
	}
	if !Evaluate([]*Policy{allow, limited}, "example.com", 80) || Evaluate([]*Policy{allow, limited}, "other.com", 80) || Evaluate([]*Policy{allow, limited}, "example.com", 443) {
		t.Fatal("layer intersection or deny priority broken")
	}
	wild := mustParse(t, `{"version":1,"allow":[{"host":"*.com","ports":null}]}`)
	if !Evaluate([]*Policy{wild}, "a.com", 65535) || Evaluate([]*Policy{wild}, "com", 80) {
		t.Fatal("public suffix wildcard semantics broken")
	}
}

func TestPolicySnapshot(t *testing.T) {
	data := []byte(`{"version":1,"allow":[{"host":"example.com","ports":[443]}],"denyCidrs":["8.8.8.0/24"]}`)
	p, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	for i := range data {
		data[i] = 0
	}
	copy := p.DenyPrefixes()
	copy[0] = netip.MustParsePrefix("0.0.0.0/0")
	if p.DenyPrefixes()[0].String() != "8.8.8.0/24" || !Evaluate([]*Policy{p}, "example.com", 443) || Evaluate([]*Policy{p}, "example.com", 80) {
		t.Fatal("policy snapshot mutated")
	}
	if (*Policy)(nil).DenyPrefixes() != nil {
		t.Fatal("nil prefix copy")
	}
}

func TestDomainPortPolicyEffectTable(t *testing.T) {
	for _, action := range []string{"deny", "allow"} {
		t.Run(action, func(t *testing.T) {
			p := mustParse(t, fmt.Sprintf(`{
				"version": 1,
				"defaultAction": %q,
				"allow": [
					{"host": "api.example.com", "ports": [443]},
					{"host": "files.example.com", "ports": [8080]},
					{"host": "*.packages.example.com", "ports": [443]}
				],
				"deny": [
					{"host": "blocked.packages.example.com", "ports": null},
					{"host": "files.example.com", "ports": [9090]}
				],
				"denyCidrs": []
			}`, action))
			for _, c := range []struct {
				host string
				port int
				want bool
			}{
				{"api.example.com", 443, true}, {"api.example.com", 8443, action == "allow"},
				{"files.example.com", 8080, true}, {"files.example.com", 9090, false},
				{"files.example.com", 80, action == "allow"}, {"cdn.packages.example.com", 443, true},
				{"blocked.packages.example.com", 443, false}, {"packages.example.com", 443, action == "allow"},
				{"other.example.com", 443, action == "allow"}, {"127.0.0.1", 8080, false},
				{"10.23.0.2", 8080, false}, {"[::1]", 443, false},
			} {
				if got := Evaluate([]*Policy{p}, c.host, c.port); got != c.want {
					t.Errorf("%s %s:%d: got %v want %v", action, c.host, c.port, got, c.want)
				}
			}
		})
	}
}

func TestDocumentationPolicy(t *testing.T) {
	fences := regexp.MustCompile("(?s)```json\\s*\\n(.*?)\\n```")
	var reference map[string]interface{}
	for _, page := range []string{"guide/confine/usage.md", "zh/guide/confine/usage.md"} {
		t.Run(page, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", page))
			if err != nil {
				t.Fatal(err)
			}
			blocks := fences.FindAllSubmatch(data, -1)
			if len(blocks) != 1 {
				t.Fatalf("expected one complete policy, got %d", len(blocks))
			}
			p, err := Parse(blocks[0][1])
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]interface{}
			if err := json.Unmarshal(blocks[0][1], &fields); err != nil {
				t.Fatal(err)
			}
			if fields["defaultAction"] != "deny" || len(fields) != 5 {
				t.Fatal("policy is incomplete or has wrong action")
			}
			if reference == nil {
				reference = fields
			} else if !reflect.DeepEqual(reference, fields) {
				t.Fatal("language mirrors disagree")
			}
			for _, c := range []struct {
				host string
				port int
				want bool
			}{
				{"api.example.com", 443, true}, {"api.example.com", 8443, false},
				{"other.example.com", 443, false}, {"127.0.0.1", 443, false},
			} {
				if got := Evaluate([]*Policy{p}, c.host, c.port); got != c.want {
					t.Errorf("%s:%d: got %v want %v", c.host, c.port, got, c.want)
				}
			}
		})
	}
}
