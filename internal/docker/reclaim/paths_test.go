package reclaim

import (
	"strings"
	"testing"
)

func mountInfo(root, point, filesystem string) []byte {
	return []byte("29 23 0:26 " + root + " " + point + " rw,nosuid,nodev,noexec,relatime shared:4 - " + filesystem + " cgroup rw\n")
}

func TestCgroupPath(t *testing.T) {
	for _, tc := range []struct {
		name, root, path, want string
	}{
		{"docker", "/", "/docker/" + testID, "docker/" + testID},
		{"systemd", "/", "/system.slice/docker-" + testID + ".scope", "system.slice/docker-" + testID + ".scope"},
		{"mount-root", "/host", "/host/docker/" + testID, "docker/" + testID},
		{"escaped-root", "/host\\040space", "/host space/docker/" + testID, "docker/" + testID},
		{"child", "/", "/docker/" + testID + "/child", "docker/" + testID + "/child"},
		{"substring", "/", "/docker/prefix-" + testID, ""},
		{"suffix", "/", "/docker/" + testID + "a", ""},
		{"short", "/", "/docker/" + testID[:12], ""},
		{"scope-substring", "/", "/docker/x-docker-" + testID + ".scope", ""},
		{"scope-suffix", "/", "/docker/docker-" + testID + ".scope.extra", ""},
		{"parent", "/", "/docker/../" + testID, ""},
		{"dot", "/", "/docker/./" + testID, ""},
		{"double-slash", "/", "/docker//" + testID, ""},
		{"trailing-slash", "/", "/docker/" + testID + "/", ""},
		{"relative", "/", "docker/" + testID, ""},
		{"control", "/", "/docker/\t" + testID, ""},
		{"nul", "/", "/docker/" + testID + "\x00", ""},
		{"escape-root", "/host", "/other/docker/" + testID, ""},
		{"root-prefix-only", "/host", "/hostname/docker/" + testID, ""},
		{"namespace-root", "/docker/" + testID, "/", ""},
		{"mount-itself", "/docker/" + testID, "/docker/" + testID, ""},
		{"invalid-mount-root", "/host/..", "/docker/" + testID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cgroupPath([]byte("0::"+tc.path+"\n"), mountInfo(tc.root, cgroupMount, "cgroup2"), testID)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted %q as %q", tc.path, got)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("got=%q err=%v want=%q", got, err, tc.want)
			}
		})
	}
}

func TestCgroupMountAndMembershipRejected(t *testing.T) {
	membership := []byte("0::/docker/" + testID + "\n")
	mount := mountInfo("/", cgroupMount, "cgroup2")
	for _, invalid := range [][]byte{nil, mountInfo("/", "/elsewhere", "cgroup2"),
		mountInfo("/", cgroupMount, "cgroup"), append(append([]byte{}, mount...), mount...),
		mountInfo("/bad\\012root", cgroupMount, "cgroup2"), mountInfo("/bad\\777", cgroupMount, "cgroup2")} {
		if _, err := cgroupPath(membership, invalid, testID); err == nil {
			t.Fatalf("accepted mount %q", invalid)
		}
	}
	for _, invalid := range [][]byte{nil, []byte("1:memory:/docker/" + testID + "\n"),
		append(append([]byte{}, membership...), membership...), []byte("0::/\n")} {
		if _, err := cgroupPath(invalid, mount, testID); err == nil {
			t.Fatalf("accepted membership %q", invalid)
		}
	}
}

func controllerMount(root, point, controller string, mountID string) []byte {
	return []byte(mountID + " 23 0:26 " + root + " " + point + " rw,nosuid,nodev,noexec - cgroup cgroup rw," + controller + "\n")
}

func TestDiscoverHybridMemoryWins(t *testing.T) {
	membership := []byte("0::/unified/" + testID + "\n5:memory:/host/docker/" + testID + "\n7:freezer:/freeze/system.slice/docker-" + testID + ".scope\n")
	mount := mountInfo("/", cgroupMount+"/unified", "cgroup2")
	mount = append(mount, controllerMount("/host", cgroupMount+"/memory", "memory", "31")...)
	mount = append(mount, controllerMount("/freeze", cgroupMount+"/freezer", "freezer", "32")...)
	p, err := discoverGroup(membership, mount, testID)
	if err != nil || p.Version != 1 || p.Memory.Relative != "docker/"+testID || p.Freezer.Relative != "system.slice/docker-"+testID+".scope" || p.Memory.MountID != 31 || p.Freezer.MountID != 32 {
		t.Fatalf("path=%+v error=%v", p, err)
	}
	s, err := encodeGroupPath(p)
	if err != nil {
		t.Fatal(err)
	}
	if roundTrip, err := decodeGroupPath(s); err != nil || roundTrip != p {
		t.Fatalf("decoded=%+v error=%v", roundTrip, err)
	}
	for _, bad := range [][]byte{mountInfo("/", cgroupMount+"/unified", "cgroup2"), append(append([]byte{}, mount...), controllerMount("/host", cgroupMount+"/memory2", "memory", "33")...)} {
		if _, err := discoverGroup(membership, bad, testID); err == nil {
			t.Fatalf("hybrid silently fell back: %s", bad)
		}
	}
}

func TestDiscoverControllerMounts(t *testing.T) {
	membership := []byte("5:memory:/docker/" + testID + "\n7:freezer:/docker/" + testID + "\n")
	for _, mountPoint := range []string{cgroupMount + "/memory", "/cgroup/memory", "/cgroup/host\\040memory", "/cgroup/back\\134slash"} {
		mount := controllerMount("/", mountPoint, "cpu,memory", "31")
		mount = append(mount, controllerMount("/", "/cgroup/freezer", "freezer", "32")...)
		p, err := discoverGroup(membership, mount, testID)
		unescaped, _ := mountUnescape(mountPoint)
		if err != nil || p.Version != 1 || p.Memory.Mount != unescaped {
			t.Fatalf("path=%+v error=%v", p, err)
		}
	}
	for _, bad := range []string{"/cgroup/memory\\011bad", "/cgroup/memory\\012bad", "/cgroup/../memory", "/cgroup/memory\\777"} {
		mount := controllerMount("/", bad, "memory", "31")
		mount = append(mount, controllerMount("/", "/cgroup/freezer", "freezer", "32")...)
		if _, err := discoverGroup(membership, mount, testID); err == nil {
			t.Fatalf("accepted mount %q", bad)
		}
	}
}

func TestDiscoverRejectsControllerIdentityAndMalformedDescriptor(t *testing.T) {
	mount := controllerMount("/", cgroupMount+"/memory", "memory", "31")
	mount = append(mount, controllerMount("/", cgroupMount+"/freezer", "freezer", "32")...)
	for _, membership := range []string{
		"5:memory:/docker/" + testID + "\n",
		"5:memory:/docker/" + testID + "\n7:freezer:/other\n",
		"5:memory,memory:/docker/" + testID + "\n7:freezer:/docker/" + testID + "\n",
		"0:memory:/docker/" + testID + "\n7:freezer:/docker/" + testID + "\n",
		"5:memory:/docker/" + testID + "\n7:freezer:/docker/../" + testID + "\n",
	} {
		if _, err := discoverGroup([]byte(membership), mount, testID); err == nil {
			t.Fatalf("accepted membership %q", membership)
		}
	}
	for _, descriptor := range []string{"docker/" + testID, "/sys/fs/cgroup/docker/" + testID, descriptorPrefix + `{}`, descriptorPrefix + `{"version":3}`, descriptorPrefix + strings.Repeat("x", readDescriptorLimit)} {
		if _, err := decodeGroupPath(descriptor); err == nil {
			t.Fatalf("accepted descriptor %q", descriptor[:min(len(descriptor), 120)])
		}
	}
}

func TestHostAndIDValidation(t *testing.T) {
	for _, host := range []string{testHost, "unix:///run/docker.sock"} {
		if !localHost(host) {
			t.Fatalf("rejected host %q", host)
		}
	}
	for _, host := range []string{"", "tcp://localhost:2375", "ssh://root@host", "http://localhost", "unix://remote/run/docker.sock",
		"unix:///", "unix:relative", "unix:///run/../docker.sock", "unix:///run//docker.sock", "unix:///run/docker.sock?x=y",
		"unix:///run/docker.sock?", "unix:///run/docker.sock#token", "unix:///run/%2e%2e/docker.sock", "unix:///run/docker%00.sock"} {
		if localHost(host) {
			t.Fatalf("accepted host %q", host)
		}
	}
	for _, id := range []string{"", testID[:12], strings.ToUpper(testID), testID + "0", strings.Repeat("g", 64)} {
		if validID(id) {
			t.Fatalf("accepted ID %q", id)
		}
	}
	if !validID(testID) {
		t.Fatal("rejected exact ID")
	}
}
