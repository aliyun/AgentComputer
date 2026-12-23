package docker

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
)

const policyTestImage = "registry.example.test/team/environment:latest"
const policyTestNetworkID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func policyTestFixture() (ContainerPolicy, container.InspectResponse) {
	policy := ContainerPolicy{
		Volumes: []VolumeMount{
			{HostPath: "/docker-host/project", ContainerPath: "/workspace"},
			{HostPath: "/docker-host/reference", ContainerPath: "/reference", ReadOnly: true},
		},
		Options: RunOptions{Memory: "1g", CPUs: "1.5", Network: "bridge"},
	}
	info := container.InspectResponse{
		Image: "sha256:original-installed-environment",
		State: &container.State{Status: "running", Running: true},
		HostConfig: &container.HostConfig{
			NetworkMode: "bridge",
			Resources:   container.Resources{Memory: 1024 * 1024 * 1024, NanoCPUs: 1500000000},
		},
		Config: &container.Config{
			Image:  policyTestImage,
			Labels: map[string]string{imageLabel: policyTestImage},
		},
		Mounts: []container.MountPoint{
			{Type: mount.TypeBind, Source: "/docker-host/project", Destination: "/workspace", RW: true},
			{Type: mount.TypeBind, Source: "/docker-host/reference", Destination: "/reference", RW: false},
		},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"bridge": {NetworkID: policyTestNetworkID},
			},
		},
	}
	return policy, info
}

func TestContainerPolicyValid(t *testing.T) {
	tests := []struct {
		name   string
		change func(*ContainerPolicy, *container.InspectResponse)
	}{
		{"exact", func(*ContainerPolicy, *container.InspectResponse) {}},
		{"equivalent resources", func(p *ContainerPolicy, _ *container.InspectResponse) {
			p.Options.Memory, p.Options.CPUs = "1024M", "1.50"
		}},
		{"bytes and exponent", func(p *ContainerPolicy, _ *container.InspectResponse) {
			p.Options.Memory, p.Options.CPUs = "1073741824", "15e-1"
		}},
		{"kilobytes", func(p *ContainerPolicy, _ *container.InspectResponse) {
			p.Options.Memory = "1048576k"
		}},
		{"blank unlimited", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Memory, p.Options.CPUs = "", ""
			info.HostConfig.Memory, info.HostConfig.NanoCPUs = 0, 0
		}},
		{"explicit unlimited", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Memory, p.Options.CPUs = "0", "0.0"
			info.HostConfig.Memory, info.HostConfig.NanoCPUs = 0, 0
		}},
		{"reordered mounts", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Mounts[0], info.Mounts[1] = info.Mounts[1], info.Mounts[0]
		}},
		{"clean Linux paths", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Volumes[0].HostPath = "/docker-host/./project/"
			p.Volumes[0].ContainerPath = "/unused/../workspace/"
			info.Mounts[0].Source = "/docker-host/unused/../project"
			info.Mounts[0].Destination = "//workspace/."
		}},
		{"same source different destinations", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Volumes[1].HostPath = p.Volumes[0].HostPath
			info.Mounts[1].Source = info.Mounts[0].Source
		}},
		{"root source", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Volumes[0].HostPath, info.Mounts[0].Source = "/", "/"
		}},
		{"no mounts", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Volumes, info.Mounts = nil, nil
		}},
		{"missing image label", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Config.Labels = nil
		}},
		{"unrelated labels", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Config.Labels["custom-label"] = "preserve user environment"
		}},
		{"installed environment preserved", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Image = "sha256:not-the-current-latest-digest"
			info.Config.Env = []string{"INSTALLED_ENV=preserve"}
		}},
		{"actual mounts authoritative", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.Binds = []string{"/unrelated:/unrelated:ro"}
			info.Mounts[0].Mode = "ro"
			info.Mounts[1].Mode = "rw"
		}},
		{"daemon defaults", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.CgroupnsMode = "host"
			info.HostConfig.IpcMode = "private"
			info.HostConfig.ShmSize = 64 * 1024 * 1024
			info.HostConfig.MemorySwap = 2 * info.HostConfig.Memory
			info.HostConfig.Runtime = "runc"
			info.AppArmorProfile = "unconfined"
		}},
		{"shareable IPC default", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.IpcMode = "shareable"
		}},
		{"daemon path restrictions", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.MaskedPaths = []string{"/proc/kcore", "/proc/keys"}
			info.HostConfig.ReadonlyPaths = []string{"/proc/sys", "/proc/sysrq-trigger"}
		}},
		{"known security options", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.SecurityOpt = []string{"no-new-privileges=true", "apparmor=docker-default", "seccomp=builtin", "label=type:custom_unconfined_name", "writable-cgroups=false"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, info := policyTestFixture()
			tt.change(&p, &info)
			before, err := json.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.validate(info, policyTestImage); err != nil {
				t.Fatal(err)
			}
			after, err := json.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatal("validation mutated inspect metadata")
			}
		})
	}
}

func TestContainerPolicyNetwork(t *testing.T) {
	for _, expected := range []string{"", "default", "bridge"} {
		for _, actual := range []string{"", "default", "bridge"} {
			t.Run(expected+"/"+actual, func(t *testing.T) {
				p, info := policyTestFixture()
				p.Options.Network, info.HostConfig.NetworkMode = expected, container.NetworkMode(actual)
				if err := p.validate(info, policyTestImage); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	for _, mode := range []string{"none", "custom-network", "host"} {
		t.Run(mode, func(t *testing.T) {
			p, info := policyTestFixture()
			p.Options.Network, info.HostConfig.NetworkMode = mode, container.NetworkMode(mode)
			info.NetworkSettings.Networks = map[string]*network.EndpointSettings{mode: {NetworkID: policyTestNetworkID}}
			if err := p.validate(info, policyTestImage); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, expected := range []string{"custom-network", policyTestNetworkID, policyTestNetworkID[:12]} {
		for _, actual := range []string{"custom-network", policyTestNetworkID, policyTestNetworkID[:8]} {
			t.Run(expected+"/"+actual, func(t *testing.T) {
				p, info := policyTestFixture()
				p.Options.Network, info.HostConfig.NetworkMode = expected, container.NetworkMode(actual)
				info.NetworkSettings.Networks = map[string]*network.EndpointSettings{"custom-network": {NetworkID: policyTestNetworkID}}
				if err := p.validate(info, policyTestImage); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestContainerPolicyNetworkNoAttachments(t *testing.T) {
	for _, mode := range []string{"bridge", "host", "none", "custom-network", policyTestNetworkID, "container:" + policyTestNetworkID} {
		for _, status := range []string{"created", "running", "exited", "", "missing state"} {
			for _, metadata := range []string{"nil", "empty"} {
				t.Run(mode+"/"+status+"/"+metadata, func(t *testing.T) {
					p, info := policyTestFixture()
					p.Options.Network, info.HostConfig.NetworkMode = mode, container.NetworkMode(mode)
					info.State = &container.State{Status: container.ContainerState(status)}
					if status == "missing state" {
						info.State = nil
					}
					info.NetworkSettings.Networks = nil
					if metadata == "empty" {
						info.NetworkSettings.Networks = map[string]*network.EndpointSettings{}
					}
					err := p.validate(info, policyTestImage)
					if status == "created" || strings.HasPrefix(mode, "container:") {
						if err != nil {
							t.Fatal(err)
						}
					} else {
						assertPolicyMismatch(t, err, "NetworkSettings.Networks")
					}
					info.NetworkSettings = nil
					assertPolicyMismatch(t, p.validate(info, policyTestImage), "NetworkSettings")
				})
			}
		}
	}
}

func TestContainerPolicyNetworkMismatch(t *testing.T) {
	tests := []struct {
		name   string
		field  string
		change func(*ContainerPolicy, *container.InspectResponse)
	}{
		{"extra attachment", "NetworkSettings.Networks", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.NetworkSettings.Networks["private-extra-network"] = &network.EndpointSettings{NetworkID: strings.Repeat("f", 64)}
		}},
		{"wrong attachment", "NetworkSettings.Networks", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.NetworkSettings.Networks = map[string]*network.EndpointSettings{"private-other-network": {NetworkID: policyTestNetworkID}}
		}},
		{"nil endpoint", "NetworkSettings.Networks", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.NetworkSettings.Networks["bridge"] = nil
		}},
		{"empty endpoint name", "NetworkSettings.Networks", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Network, info.HostConfig.NetworkMode = policyTestNetworkID, policyTestNetworkID
			info.NetworkSettings.Networks = map[string]*network.EndpointSettings{"": {NetworkID: policyTestNetworkID}}
		}},
		{"expected ID mismatch", "NetworkSettings.Networks", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Network = strings.Repeat("f", 64)
		}},
		{"actual ID mismatch", "HostConfig.NetworkMode", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Network = policyTestNetworkID[:12]
			info.HostConfig.NetworkMode = container.NetworkMode(strings.Repeat("f", 64))
		}},
		{"actual name mismatch", "HostConfig.NetworkMode", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Network = policyTestNetworkID
			info.HostConfig.NetworkMode = "private-other-network"
		}},
		{"created mismatched modes", "HostConfig.NetworkMode", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Network = "private-custom-network"
			info.State.Status = "created"
			info.NetworkSettings.Networks = nil
		}},
		{"created extra attachment", "NetworkSettings.Networks", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.State.Status = "created"
			info.NetworkSettings.Networks["private-extra-network"] = &network.EndpointSettings{}
		}},
		{"created wrong attachment", "NetworkSettings.Networks", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.State.Status = "created"
			info.NetworkSettings.Networks = map[string]*network.EndpointSettings{"private-other-network": {}}
		}},
		{"container attachments", "NetworkSettings.Networks", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Network, info.HostConfig.NetworkMode = "container:"+policyTestNetworkID, "container:"+policyTestNetworkID
		}},
		{"container reference mismatch", "HostConfig.NetworkMode", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Network = "container:" + policyTestNetworkID
			info.HostConfig.NetworkMode = container.NetworkMode("container:" + strings.Repeat("f", 64))
			info.NetworkSettings.Networks = nil
		}},
		{"container name needs resolution", "HostConfig.NetworkMode", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Network, info.HostConfig.NetworkMode = "container:private-name", "container:private-name"
			info.NetworkSettings.Networks = nil
		}},
		{"container short ID", "HostConfig.NetworkMode", func(p *ContainerPolicy, info *container.InspectResponse) {
			p.Options.Network, info.HostConfig.NetworkMode = "container:"+policyTestNetworkID[:12], container.NetworkMode("container:"+policyTestNetworkID[:12])
			info.NetworkSettings.Networks = nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, info := policyTestFixture()
			tt.change(&p, &info)
			assertPolicyMismatch(t, p.validate(info, policyTestImage), tt.field)
		})
	}
}

func TestContainerPolicyNetworkIDValidation(t *testing.T) {
	for _, id := range []string{"", "private-network", policyTestNetworkID[:12], policyTestNetworkID + "0", strings.ToUpper(policyTestNetworkID), policyTestNetworkID[:63] + "g"} {
		t.Run(id, func(t *testing.T) {
			p, info := policyTestFixture()
			p.Options.Network, info.HostConfig.NetworkMode = "custom-network", "custom-network"
			info.NetworkSettings.Networks = map[string]*network.EndpointSettings{"custom-network": {NetworkID: id}}
			if err := p.validate(info, policyTestImage); err != nil {
				t.Fatal(err)
			}
			ref := id
			if len(ref) > 4 {
				ref = ref[:4]
			}
			p.Options.Network, info.HostConfig.NetworkMode = ref, container.NetworkMode(ref)
			assertPolicyMismatch(t, p.validate(info, policyTestImage), "NetworkSettings.Networks")
			p.Options.Network = "custom-network"
			assertPolicyMismatch(t, p.validate(info, policyTestImage), "HostConfig.NetworkMode")
		})
	}
	for _, ref := range []string{"", "private", policyTestNetworkID + "0", strings.ToUpper(policyTestNetworkID[:12])} {
		if policyNetworkRefMatches(ref, "custom-network", policyTestNetworkID) {
			t.Fatalf("invalid network reference %q matched", ref)
		}
	}
}

func TestContainerPolicyMismatch(t *testing.T) {
	tests := []struct {
		name   string
		field  string
		change func(*ContainerPolicy, *container.InspectResponse)
	}{
		{"missing config", "Config", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Config = nil }},
		{"missing host config", "HostConfig", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig = nil }},
		{"image", "Config.Image", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Config.Image = "private-user-image" }},
		{"image tag", "Config.Image", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Config.Image = "registry.example.test/team/environment:old"
		}},
		{"image prefix", "Config.Image", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Config.Image = policyTestImage + "-other"
		}},
		{"missing image", "Config.Image", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Config.Image = "" }},
		{"digest instead of configured image", "Config.Image", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Config.Image = info.Image }},
		{"image label", "Config.Labels.agentcomputer.image", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Config.Labels[imageLabel] = "private-label-image"
		}},
		{"empty image label", "Config.Labels.agentcomputer.image", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Config.Labels[imageLabel] = "" }},
		{"memory exact", "HostConfig.Memory", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.Memory++ }},
		{"missing memory limit", "HostConfig.Memory", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.Memory = 0 }},
		{"blank memory means unlimited", "HostConfig.Memory", func(p *ContainerPolicy, _ *container.InspectResponse) { p.Options.Memory = "" }},
		{"cpus exact", "HostConfig.NanoCPUs", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.NanoCPUs++ }},
		{"missing cpu limit", "HostConfig.NanoCPUs", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.NanoCPUs = 0 }},
		{"blank cpus means unlimited", "HostConfig.NanoCPUs", func(p *ContainerPolicy, _ *container.InspectResponse) { p.Options.CPUs = "" }},
		{"network", "HostConfig.NetworkMode", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.NetworkMode = "none" }},
		{"unexpected host network", "HostConfig.NetworkMode", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.NetworkMode = "host" }},
		{"missing mount", "Mounts", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts = info.Mounts[:1] }},
		{"extra mount", "Mounts", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Mounts = append(info.Mounts, container.MountPoint{Type: mount.TypeBind, Source: "/secret-extra", Destination: "/extra", RW: true})
		}},
		{"volume mount", "Mounts.Type", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[0].Type = mount.TypeVolume }},
		{"tmpfs mount", "Mounts.Type", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[0].Type = mount.TypeTmpfs }},
		{"missing mount type", "Mounts.Type", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[0].Type = "" }},
		{"source", "Mounts.Source", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[0].Source = "/private-source" }},
		{"source relative", "Mounts.Source", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Mounts[0].Source = "docker-host/project"
		}},
		{"source missing", "Mounts.Source", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[0].Source = "" }},
		{"source NUL", "Mounts.Source", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[0].Source += "\x00" }},
		{"destination", "Mounts.Destination", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Mounts[0].Destination = "/private-destination"
		}},
		{"destination relative", "Mounts.Destination", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[0].Destination = "workspace" }},
		{"destination missing", "Mounts.Destination", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[0].Destination = "" }},
		{"destination NUL", "Mounts.Destination", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[0].Destination += "\x00" }},
		{"unexpected writable", "Mounts.RW", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[1].RW = true }},
		{"unexpected readonly", "Mounts.RW", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[0].RW = false }},
		{"duplicate actual mount", "Mounts.Destination", func(_ *ContainerPolicy, info *container.InspectResponse) { info.Mounts[1] = info.Mounts[0] }},
		{"duplicate cleaned actual destination", "Mounts.Destination", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.Mounts[1].Destination = "/workspace/."
		}},
		{"duplicate expected mount", "Volumes.ContainerPath", func(p *ContainerPolicy, _ *container.InspectResponse) {
			p.Volumes = append(p.Volumes, p.Volumes[0])
		}},
		{"duplicate cleaned expected destination", "Volumes.ContainerPath", func(p *ContainerPolicy, _ *container.InspectResponse) {
			p.Volumes[1].ContainerPath = "/workspace/."
		}},
		{"privileged", "HostConfig.Privileged", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.Privileged = true }},
		{"capabilities", "HostConfig.CapAdd", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.CapAdd = []string{"SYS_ADMIN"}
		}},
		{"devices", "HostConfig.Devices", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.Devices = []container.DeviceMapping{{PathOnHost: "/dev/private-device", PathInContainer: "/dev/device", CgroupPermissions: "rwm"}}
		}},
		{"device requests", "HostConfig.DeviceRequests", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.DeviceRequests = []container.DeviceRequest{{Count: -1, Capabilities: [][]string{{"gpu"}}}}
		}},
		{"device cgroup rules", "HostConfig.DeviceCgroupRules", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.DeviceCgroupRules = []string{"a *:* rwm"}
		}},
		{"host pid namespace", "HostConfig.PidMode", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.PidMode = "host" }},
		{"container pid namespace", "HostConfig.PidMode", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.PidMode = "container:" + policyTestNetworkID
		}},
		{"named container pid namespace", "HostConfig.PidMode", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.PidMode = "container:private-name"
		}},
		{"host ipc namespace", "HostConfig.IpcMode", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.IpcMode = "host" }},
		{"container ipc namespace", "HostConfig.IpcMode", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.IpcMode = "container:" + policyTestNetworkID
		}},
		{"named container ipc namespace", "HostConfig.IpcMode", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.IpcMode = "container:private-name"
		}},
		{"host uts namespace", "HostConfig.UTSMode", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.UTSMode = "host" }},
		{"host user namespace", "HostConfig.UsernsMode", func(_ *ContainerPolicy, info *container.InspectResponse) { info.HostConfig.UsernsMode = "host" }},
		{"empty masked paths", "HostConfig.MaskedPaths", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.MaskedPaths = []string{}
		}},
		{"empty readonly paths", "HostConfig.ReadonlyPaths", func(_ *ContainerPolicy, info *container.InspectResponse) {
			info.HostConfig.ReadonlyPaths = []string{}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, info := policyTestFixture()
			tt.change(&p, &info)
			assertPolicyMismatch(t, p.validate(info, policyTestImage), tt.field)
		})
	}
}

func TestContainerPolicySecurityOptions(t *testing.T) {
	for _, option := range []string{
		"no-new-privileges", "no-new-privileges=true", "no-new-privileges:true",
		"seccomp=builtin", "seccomp:builtin", "seccomp=", "seccomp:",
		"apparmor=docker-default", "apparmor:docker-default", "apparmor=", "apparmor:",
		"writable-cgroups=false", "writable-cgroups:false", "writable-cgroups=0",
	} {
		t.Run("allowed/"+option, func(t *testing.T) {
			p, info := policyTestFixture()
			info.HostConfig.SecurityOpt = []string{option}
			if err := p.validate(info, policyTestImage); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, option := range []string{
		"seccomp=unconfined", "seccomp:unconfined", "apparmor=unconfined", "apparmor:unconfined",
		"seccomp=/private/profile.json", "seccomp:custom-profile", "seccomp=default", "seccomp",
		`seccomp={"defaultAction":"SCMP_ACT_ALLOW"}`, `seccomp:{"defaultAction":"SCMP_ACT_ALLOW"}`,
		`seccomp={"defaultAction":"SCMP_ACT_ERRNO"}`, "seccomp={}", "seccomp=null",
		"apparmor=private-profile", "apparmor:private-profile", "apparmor",
		"writable-cgroups", "writable-cgroups=true", "writable-cgroups:true", "writable-cgroups=1",
		"writable-cgroups=T", "writable-cgroups=True", "writable-cgroups=TRUE", "writable-cgroups=invalid",
		"label=disable", "label:disable", "disable",
	} {
		t.Run("rejected/"+option, func(t *testing.T) {
			p, info := policyTestFixture()
			info.HostConfig.SecurityOpt = []string{"no-new-privileges=true", option}
			assertPolicyMismatch(t, p.validate(info, policyTestImage), "HostConfig.SecurityOpt")
		})
	}
}

func TestContainerPolicyCPUOverrides(t *testing.T) {
	for _, cpus := range []string{"1.5", ""} {
		for _, value := range []int64{-1, 1, 100000} {
			p, info := policyTestFixture()
			p.Options.CPUs = cpus
			if cpus == "" {
				info.HostConfig.NanoCPUs = 0
			}
			info.HostConfig.CPUQuota = value
			assertPolicyMismatch(t, p.validate(info, policyTestImage), "HostConfig.CPUQuota")
			info.HostConfig.CPUQuota, info.HostConfig.CPUPeriod = 0, value
			assertPolicyMismatch(t, p.validate(info, policyTestImage), "HostConfig.CPUPeriod")
		}
	}
}

func TestContainerPolicyInvalidPaths(t *testing.T) {
	for _, value := range []string{"", "relative", "../outside", `C:\host\project`, "/private\x00/path", "/private:ro"} {
		t.Run(value, func(t *testing.T) {
			p, info := policyTestFixture()
			p.Volumes[0].HostPath = value
			assertPolicyMismatch(t, p.validate(info, policyTestImage), "Volumes.HostPath")
			p, info = policyTestFixture()
			p.Volumes[0].ContainerPath = value
			assertPolicyMismatch(t, p.validate(info, policyTestImage), "Volumes.ContainerPath")
		})
	}
	for _, value := range []string{"/", "/workspace/.."} {
		t.Run("root destination "+value, func(t *testing.T) {
			p, info := policyTestFixture()
			p.Volumes[0].ContainerPath = value
			assertPolicyMismatch(t, p.validate(info, policyTestImage), "Volumes.ContainerPath")
		})
	}
}

func TestContainerPolicyInvalidResources(t *testing.T) {
	for _, value := range []string{"private-user-text", " ", "-1", "-1g", "1.5g", "1garbage", "1gb", "9223372036854775808", "17179869184g", "9223372036854775807k"} {
		t.Run("memory/"+value, func(t *testing.T) {
			p, info := policyTestFixture()
			p.Options.Memory = value
			info.HostConfig.Memory = 0
			assertPolicyMismatch(t, p.validate(info, policyTestImage), "Options.Memory")
		})
	}
	for _, value := range []string{"private-user-text", " ", "-1", "-0.5", "NaN", "Inf", "+Inf", "-Inf", "1.5garbage", "1e309", "9223372036.854776", "18446744073.709552"} {
		t.Run("cpus/"+value, func(t *testing.T) {
			p, info := policyTestFixture()
			p.Options.CPUs = value
			info.HostConfig.NanoCPUs = 0
			assertPolicyMismatch(t, p.validate(info, policyTestImage), "Options.CPUs")
		})
	}
}

func TestContainerPolicyMissingInspectMetadata(t *testing.T) {
	assertPolicyMismatch(t, (ContainerPolicy{}).validate(container.InspectResponse{}, policyTestImage), "Config")
}

func assertPolicyMismatch(t *testing.T, err error, field string) {
	t.Helper()
	want := "environment retained; config mismatch: " + field + "; needs explicit resolution"
	if err == nil || err.Error() != want {
		t.Fatalf("validate error = %v, want %q", err, want)
	}
}
