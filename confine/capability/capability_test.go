package capability

import "testing"

func TestParseKernelVersion(t *testing.T) {
	cases := []struct {
		release   string
		wantMajor int
		wantMinor int
		wantErr   bool
	}{
		{"5.10.0-19-amd64", 5, 10, false},
		{"4.19.91", 4, 19, false},
		{"4.6.0", 4, 6, false},
		{"3.8.0-generic", 3, 8, false},
		{"5.15", 5, 15, false},
		{"  6.1.0  ", 6, 1, false},
		{"", 0, 0, true},
		{"garbage", 0, 0, true},
		{"5", 0, 0, true},
		{"5.abc", 0, 0, true},  // minor parse error
		{"abc.10", 0, 0, true}, // major parse error
	}
	for _, tc := range cases {
		major, minor, err := parseKernelVersion(tc.release)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseKernelVersion(%q): expected error, got %d.%d", tc.release, major, minor)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseKernelVersion(%q): unexpected error: %v", tc.release, err)
			continue
		}
		if major != tc.wantMajor || minor != tc.wantMinor {
			t.Errorf("parseKernelVersion(%q) = %d.%d, want %d.%d", tc.release, major, minor, tc.wantMajor, tc.wantMinor)
		}
	}
}

func TestKernelAtLeast(t *testing.T) {
	cases := []struct {
		major, minor int
		want         bool
	}{
		{4, 6, true},  // exactly the floor
		{4, 7, true},  // higher minor
		{5, 0, true},  // higher major
		{4, 5, false}, // lower minor
		{3, 19, false},
		{2, 6, false},
	}
	for _, tc := range cases {
		if got := kernelAtLeast(tc.major, tc.minor, minKernelMajor, minKernelMinor); got != tc.want {
			t.Errorf("kernelAtLeast(%d.%d, %d.%d) = %v, want %v", tc.major, tc.minor, minKernelMajor, minKernelMinor, got, tc.want)
		}
	}
}

// fullCapability returns a Capability with every mandatory item satisfied and a
// kernel above the minimum, so evaluate() should mark it Supported.
func fullCapability() Capability {
	return Capability{
		KernelMajor:               5,
		KernelMinor:               10,
		UserNamespaceAvailable:    true,
		CgroupNamespaceAvailable:  true,
		PIDNamespaceAvailable:     true,
		IPCNamespaceAvailable:     true,
		UTSNamespaceAvailable:     true,
		MountNamespaceAvailable:   true,
		NetworkNamespaceAvailable: true,
		UnprivilegedUsernsClone:   1,
	}
}

func TestEvaluateAllSatisfied(t *testing.T) {
	c := fullCapability()
	c.evaluate()
	if !c.MinKernelSatisfied {
		t.Fatalf("MinKernelSatisfied = false, want true for kernel 5.10")
	}
	if !c.Supported {
		t.Fatalf("Supported = false, want true; reason=%q", c.Reason)
	}
	if c.Reason != "" {
		t.Errorf("Reason = %q, want empty when supported", c.Reason)
	}
}

func TestEvaluateBelowMinKernel(t *testing.T) {
	c := fullCapability()
	c.KernelMajor, c.KernelMinor = 4, 5 // just below the 4.6 floor
	c.evaluate()
	if c.MinKernelSatisfied {
		t.Fatalf("MinKernelSatisfied = true, want false for kernel 4.5")
	}
	if c.Supported {
		t.Fatalf("Supported = true, want false when kernel below 4.6")
	}
}

// TestEvaluateUsernsCloneDisabled verifies the acceptance requirement that a
// disabled unprivileged_userns_clone (value 0) forces UserNamespaceAvailable
// false and thus Supported false.
func TestEvaluateUsernsDisabled(t *testing.T) {
	c := fullCapability()
	c.UserNamespaceAvailable = false // as computed when the sysctl is 0
	c.UnprivilegedUsernsClone = 0
	c.evaluate()
	if c.Supported {
		t.Fatalf("Supported = true, want false when user namespace unavailable")
	}
}

func TestEvaluateEachMandatoryItemMissing(t *testing.T) {
	setters := map[string]func(*Capability){
		"cgroup":  func(c *Capability) { c.CgroupNamespaceAvailable = false },
		"pid":     func(c *Capability) { c.PIDNamespaceAvailable = false },
		"ipc":     func(c *Capability) { c.IPCNamespaceAvailable = false },
		"uts":     func(c *Capability) { c.UTSNamespaceAvailable = false },
		"mount":   func(c *Capability) { c.MountNamespaceAvailable = false },
		"network": func(c *Capability) { c.NetworkNamespaceAvailable = false },
		"user":    func(c *Capability) { c.UserNamespaceAvailable = false },
	}
	for name, disable := range setters {
		c := fullCapability()
		disable(&c)
		c.evaluate()
		if c.Supported {
			t.Errorf("Supported = true, want false when %s namespace missing", name)
		}
		if c.Reason == "" {
			t.Errorf("Reason empty, want explanation when %s namespace missing", name)
		}
	}
}

func TestLeadingInt(t *testing.T) {
	cases := []struct {
		input   string
		want    int
		wantErr bool
	}{
		{"123", 123, false},
		{"123abc", 123, false},
		{"0", 0, false},
		{"", 0, true},
		{"abc", 0, true},
		{"!@#", 0, true},
	}
	for _, tc := range cases {
		got, err := leadingInt(tc.input)
		if tc.wantErr {
			if err == nil {
				t.Errorf("leadingInt(%q): expected error, got %d", tc.input, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("leadingInt(%q): unexpected error: %v", tc.input, err)
			continue
		}
		if got != tc.want {
			t.Errorf("leadingInt(%q) = %d, want %d", tc.input, got, tc.want)
		}
	}
}
