package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
)

type ContainerPolicy struct {
	Volumes []VolumeMount
	Options RunOptions
}

func (p ContainerPolicy) digest() (string, error) {
	data, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (p ContainerPolicy) validate(info container.InspectResponse, image string) error {
	if info.Config == nil {
		return policyMismatch("Config")
	}
	if info.HostConfig == nil {
		return policyMismatch("HostConfig")
	}
	if info.Config.Image != image {
		return policyMismatch("Config.Image")
	}
	if label, present := info.Config.Labels[imageLabel]; present && label != image {
		return policyMismatch("Config.Labels.agentcomputer.image")
	}
	if info.Config.WorkingDir != p.Options.WorkingDir {
		return policyMismatch("Config.WorkingDir")
	}
	if err := p.validateEnv(info.Config.Env); err != nil {
		return err
	}
	if err := p.validatePorts(info); err != nil {
		return err
	}

	memory, err := p.memoryLimit(info)
	if err != nil {
		return err
	}
	cpus, err := policyCPUs(p.Options.CPUs)
	if err != nil {
		return err
	}
	host := info.HostConfig
	if host.Memory != memory {
		return policyMismatch("HostConfig.Memory")
	}
	if host.NanoCPUs != cpus {
		return policyMismatch("HostConfig.NanoCPUs")
	}
	if host.CPUQuota != 0 {
		return policyMismatch("HostConfig.CPUQuota")
	}
	if host.CPUPeriod != 0 {
		return policyMismatch("HostConfig.CPUPeriod")
	}
	if err := p.validateNetwork(info); err != nil {
		return err
	}
	if host.Privileged {
		return policyMismatch("HostConfig.Privileged")
	}
	if len(host.CapAdd) != 0 {
		return policyMismatch("HostConfig.CapAdd")
	}
	if len(host.Devices) != 0 {
		return policyMismatch("HostConfig.Devices")
	}
	if len(host.DeviceRequests) != 0 {
		return policyMismatch("HostConfig.DeviceRequests")
	}
	if len(host.DeviceCgroupRules) != 0 {
		return policyMismatch("HostConfig.DeviceCgroupRules")
	}
	if host.PidMode.IsHost() || host.PidMode.IsContainer() {
		return policyMismatch("HostConfig.PidMode")
	}
	if host.IpcMode.IsHost() || host.IpcMode.IsContainer() {
		return policyMismatch("HostConfig.IpcMode")
	}
	if host.UTSMode.IsHost() {
		return policyMismatch("HostConfig.UTSMode")
	}
	if host.UsernsMode.IsHost() {
		return policyMismatch("HostConfig.UsernsMode")
	}
	// Host cgroup namespaces and absent LSM profiles can be daemon defaults.
	for _, option := range host.SecurityOpt {
		key, value, found := strings.Cut(option, "=")
		if !found {
			key, value, found = strings.Cut(option, ":")
		}
		switch key {
		case "seccomp":
			if !found || (value != "" && value != "builtin") {
				return policyMismatch("HostConfig.SecurityOpt")
			}
		case "apparmor":
			if !found || (value != "" && value != "docker-default") {
				return policyMismatch("HostConfig.SecurityOpt")
			}
		case "writable-cgroups":
			writable, err := strconv.ParseBool(value)
			if !found || err != nil || writable {
				return policyMismatch("HostConfig.SecurityOpt")
			}
		case "label":
			if value == "disable" {
				return policyMismatch("HostConfig.SecurityOpt")
			}
		case "disable":
			return policyMismatch("HostConfig.SecurityOpt")
		}
	}
	if host.MaskedPaths != nil && len(host.MaskedPaths) == 0 {
		return policyMismatch("HostConfig.MaskedPaths")
	}
	if host.ReadonlyPaths != nil && len(host.ReadonlyPaths) == 0 {
		return policyMismatch("HostConfig.ReadonlyPaths")
	}

	expected := make(map[string]VolumeMount, len(p.Volumes))
	for _, volume := range p.Volumes {
		source, ok := policyMountPath(volume.HostPath)
		if !ok {
			return policyMismatch("Volumes.HostPath")
		}
		destination, ok := policyMountPath(volume.ContainerPath)
		if !ok || destination == "/" {
			return policyMismatch("Volumes.ContainerPath")
		}
		if _, duplicate := expected[destination]; duplicate {
			return policyMismatch("Volumes.ContainerPath")
		}
		expected[destination] = VolumeMount{HostPath: source, ContainerPath: destination, ReadOnly: volume.ReadOnly}
	}
	if len(info.Mounts) != len(expected) {
		return policyMismatch("Mounts")
	}
	for _, actual := range info.Mounts {
		if actual.Type != mount.TypeBind {
			return policyMismatch("Mounts.Type")
		}
		source, ok := policyMountPath(actual.Source)
		if !ok {
			return policyMismatch("Mounts.Source")
		}
		destination, ok := policyMountPath(actual.Destination)
		if !ok {
			return policyMismatch("Mounts.Destination")
		}
		volume, exists := expected[destination]
		if !exists {
			return policyMismatch("Mounts.Destination")
		}
		if source != volume.HostPath {
			return policyMismatch("Mounts.Source")
		}
		if actual.RW == volume.ReadOnly {
			return policyMismatch("Mounts.RW")
		}
		delete(expected, destination)
	}
	return nil
}

func (p ContainerPolicy) validateEnv(actual []string) error {
	values := make(map[string]string, len(actual))
	for _, entry := range actual {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	for key, expected := range p.Options.Env {
		if actual, ok := values[key]; !ok || actual != expected {
			return policyMismatch("Config.Env")
		}
	}
	return nil
}

func (p ContainerPolicy) validatePorts(info container.InspectResponse) error {
	expectedExposed := make(network.PortSet, len(p.Options.Ports))
	expectedBindings := make(network.PortMap, len(p.Options.Ports))
	for _, mapping := range p.Options.Ports {
		port := mappingPort(mapping.ContainerPort)
		expectedExposed[port] = struct{}{}
		expectedBindings[port] = append(expectedBindings[port], network.PortBinding{
			HostIP: mappingHostIP(mapping.HostIP), HostPort: strconv.Itoa(int(mapping.HostPort)),
		})
	}
	for port := range expectedExposed {
		if _, ok := info.Config.ExposedPorts[port]; !ok {
			return policyMismatch("Config.ExposedPorts")
		}
	}
	actual := info.HostConfig.PortBindings
	if len(actual) != len(expectedBindings) {
		return policyMismatch("HostConfig.PortBindings")
	}
	for port, expected := range expectedBindings {
		bindings, ok := actual[port]
		if !ok || len(bindings) != len(expected) {
			return policyMismatch("HostConfig.PortBindings")
		}
		for i := range expected {
			if bindings[i] != expected[i] {
				return policyMismatch("HostConfig.PortBindings")
			}
		}
	}
	return nil
}

func policyMismatch(field string) error {
	return fmt.Errorf("environment retained; config mismatch: %s; needs explicit resolution", field)
}

func (p ContainerPolicy) validateNetwork(info container.InspectResponse) error {
	expected := policyNetwork(p.Options.Network)
	actual := policyNetwork(string(info.HostConfig.NetworkMode))
	shared := strings.HasPrefix(expected, "container:") || strings.HasPrefix(actual, "container:")
	if shared {
		if expected != actual || !policyFullID(strings.TrimPrefix(expected, "container:")) {
			return policyMismatch("HostConfig.NetworkMode")
		}
	} else if expected == "bridge" || expected == "host" || expected == "none" {
		if expected != actual {
			return policyMismatch("HostConfig.NetworkMode")
		}
	}
	if info.NetworkSettings == nil {
		return policyMismatch("NetworkSettings")
	}
	networks := info.NetworkSettings.Networks
	if shared {
		if len(networks) != 0 {
			return policyMismatch("NetworkSettings.Networks")
		}
		return nil
	}
	if len(networks) == 0 {
		if expected != actual {
			return policyMismatch("HostConfig.NetworkMode")
		}
		if info.State != nil && info.State.Status == "created" {
			return nil
		}
		return policyMismatch("NetworkSettings.Networks")
	}
	if len(networks) != 1 {
		return policyMismatch("NetworkSettings.Networks")
	}
	for name, endpoint := range networks {
		if name == "" || endpoint == nil || !policyNetworkRefMatches(expected, name, endpoint.NetworkID) {
			return policyMismatch("NetworkSettings.Networks")
		}
		if !policyNetworkRefMatches(actual, name, endpoint.NetworkID) {
			return policyMismatch("HostConfig.NetworkMode")
		}
	}
	return nil
}

func policyNetworkRefMatches(ref, name, id string) bool {
	return ref == name || (ref != "" && policyFullID(id) && strings.HasPrefix(id, ref))
}

func policyFullID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func policyNetwork(network string) string {
	if network == "" || network == "default" {
		return "bridge"
	}
	return network
}

func policyMountPath(value string) (string, bool) {
	// Sources belong to the Docker host, not necessarily this machine.
	if !path.IsAbs(value) || strings.ContainsAny(value, "\x00:") {
		return "", false
	}
	return path.Clean(value), true
}

func policyMemory(value string) (int64, error) {
	if value == "" {
		return 0, nil
	}
	memory, err := parseMemory(value)
	if err != nil {
		return 0, policyMismatch("Options.Memory")
	}
	// The legacy parser accepts numeric prefixes and unchecked multiplication.
	number, multiplier := value, int64(1)
	switch value[len(value)-1] {
	case 'k', 'K':
		number, multiplier = value[:len(value)-1], 1024
	case 'm', 'M':
		number, multiplier = value[:len(value)-1], 1024*1024
	case 'g', 'G':
		number, multiplier = value[:len(value)-1], 1024*1024*1024
	}
	n, err := strconv.ParseInt(number, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64/multiplier || memory != n*multiplier {
		return 0, policyMismatch("Options.Memory")
	}
	return memory, nil
}

func policyCPUs(value string) (int64, error) {
	if value == "" {
		return 0, nil
	}
	cpus, err := parseCPUs(value)
	if err != nil {
		return 0, policyMismatch("Options.CPUs")
	}
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n*1e9 >= float64(math.MaxInt64) || cpus < 0 {
		return 0, policyMismatch("Options.CPUs")
	}
	return cpus, nil
}
