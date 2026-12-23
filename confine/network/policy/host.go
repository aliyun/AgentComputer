package policy

import (
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
)

// NormalizeHost accepts ASCII DNS names, retaining A-labels as ASCII. It never
// invokes a resolver or interprets legacy inet_aton forms as DNS names.
func NormalizeHost(input string) (string, error) {
	if input == "" || len(input) > 254 {
		return "", errors.New("invalid hostname length")
	}
	for _, c := range []byte(input) {
		if c > 127 || !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return "", errors.New("invalid hostname character")
		}
	}
	host := strings.ToLower(strings.TrimSuffix(input, "."))
	if host == "" || len(host) > 253 {
		return "", errors.New("invalid hostname length")
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return "", errors.New("ip target forbidden")
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("invalid hostname label")
		}
		if strings.HasPrefix(label, "xn--") && !validALabel(label[4:]) {
			return "", errors.New("invalid a-label")
		}
	}
	// Numeric final labels also reject integer, abbreviated, octal and dotted
	// hex addresses (including oversized variants), without a permissive parser.
	last := labels[len(labels)-1]
	if numeric(last, 10) || (strings.HasPrefix(last, "0x") && numeric(last[2:], 16)) {
		return "", errors.New("numeric hostname forbidden")
	}
	return host, nil
}

func numeric(s string, base int) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c >= '0' && c <= '9' || base == 16 && c >= 'a' && c <= 'f' {
			continue
		}
		return false
	}
	return true
}

// ParseAuthority accepts a DNS hostname and an optional canonical decimal TCP
// port. Brackets, multiple colons, userinfo and URL syntax are never accepted.
func ParseAuthority(input string, defaultPort int, requirePort bool) (host string, port int, err error) {
	host = input
	port = defaultPort
	if i := strings.IndexByte(input, ':'); i >= 0 {
		host = input[:i]
		s := input[i+1:]
		if len(s) == 0 || len(s) > 5 || s[0] == '0' || !numeric(s, 10) {
			return "", 0, errors.New("invalid authority port")
		}
		port, err = strconv.Atoi(s)
		if err != nil {
			return "", 0, errors.New("invalid authority port")
		}
	} else if requirePort {
		return "", 0, errors.New("explicit port required")
	}
	if port < 1 || port > 65535 {
		return "", 0, errors.New("authority port out of range")
	}
	host, err = NormalizeHost(host)
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

// Validate the RFC 3492 payload with bounded arithmetic and a canonical
// round-trip. Decoding is only validation: it never changes the target name.
// Non-letter/mark/number Unicode (controls, separators, private use, joiners,
// symbols) and leading combining marks are deliberately not accepted.
func validALabel(payload string) bool {
	decoded, ok := decodePunycode(payload)
	if !ok || len(decoded) == 0 || unicode.IsMark(decoded[0]) {
		return false
	}
	nonASCII := false
	for _, r := range decoded {
		if r >= 128 {
			nonASCII = true
		}
		if r != '-' && !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r) {
			return false
		}
	}
	if decoded[0] == '-' || decoded[len(decoded)-1] == '-' {
		return false
	}
	return nonASCII && encodePunycode(decoded) == payload
}

const punyMax = int64(1<<31 - 1)

func punyAdapt(delta, points int64, first bool) int64 {
	if first {
		delta /= 700
	} else {
		delta /= 2
	}
	delta += delta / points
	k := int64(0)
	for delta > 455 {
		delta /= 35
		k += 36
	}
	return k + 36*delta/(delta+38)
}

func punyThreshold(k, bias int64) int64 {
	if k <= bias {
		return 1
	}
	if k >= bias+26 {
		return 26
	}
	return k - bias
}

func decodePunycode(s string) ([]rune, bool) {
	out := make([]rune, 0, len(s))
	pos := 0
	if end := strings.LastIndexByte(s, '-'); end >= 0 {
		for _, c := range s[:end] {
			out = append(out, c)
		}
		pos = end + 1
	}
	n, i, bias := int64(128), int64(0), int64(72)
	for pos < len(s) {
		old, w := i, int64(1)
		for k := int64(36); ; k += 36 {
			if pos >= len(s) {
				return nil, false
			}
			c := s[pos]
			pos++
			digit := int64(-1)
			if c >= 'a' && c <= 'z' {
				digit = int64(c - 'a')
			} else if c >= '0' && c <= '9' {
				digit = int64(c-'0') + 26
			}
			if digit < 0 || digit > (punyMax-i)/w {
				return nil, false
			}
			i += digit * w
			t := punyThreshold(k, bias)
			if digit < t {
				break
			}
			if w > punyMax/(36-t) {
				return nil, false
			}
			w *= 36 - t
		}
		points := int64(len(out) + 1)
		bias = punyAdapt(i-old, points, old == 0)
		n += i / points
		if n > unicode.MaxRune || n >= 0xd800 && n <= 0xdfff {
			return nil, false
		}
		i %= points
		out = append(out, 0)
		copy(out[int(i)+1:], out[int(i):])
		out[i] = rune(n)
		i++
	}
	return out, true
}

func encodePunycode(input []rune) string {
	var out strings.Builder
	basic := int64(0)
	for _, r := range input {
		if r < 128 {
			out.WriteByte(byte(r))
			basic++
		}
	}
	h := basic
	if basic > 0 {
		out.WriteByte('-')
	}
	n, delta, bias := int64(128), int64(0), int64(72)
	for h < int64(len(input)) {
		m := int64(unicode.MaxRune)
		for _, r := range input {
			if int64(r) >= n && int64(r) < m {
				m = int64(r)
			}
		}
		delta += (m - n) * (h + 1)
		n = m
		for _, r := range input {
			if int64(r) < n {
				delta++
			}
			if int64(r) != n {
				continue
			}
			q := delta
			for k := int64(36); ; k += 36 {
				t := punyThreshold(k, bias)
				if q < t {
					break
				}
				out.WriteByte(punyDigit(t + (q-t)%(36-t)))
				q = (q - t) / (36 - t)
			}
			out.WriteByte(punyDigit(q))
			bias = punyAdapt(delta, h+1, h == basic)
			delta = 0
			h++
		}
		delta++
		n++
	}
	return out.String()
}

func punyDigit(d int64) byte {
	if d < 26 {
		return byte(d) + 'a'
	}
	return byte(d-26) + '0'
}
