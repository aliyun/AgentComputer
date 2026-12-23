package docker

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"agentcomputer/internal/docker/reclaim"

	"github.com/moby/moby/api/types/network"
)

type VolumeMount struct {
	HostPath      string
	ContainerPath string
	ReadOnly      bool
}

type PortMapping struct {
	HostIP        string
	HostPort      uint16
	ContainerPort uint16
}

// mappingPort and mappingHostIP translate validated mappings into the moby API
// port types. ParsePortMappings guarantees a valid IPv4 host and nonzero ports,
// so the zero-value fallbacks are unreachable for parsed mappings.
func mappingPort(num uint16) network.Port {
	port, _ := network.PortFrom(num, network.TCP)
	return port
}

func mappingHostIP(hostIP string) netip.Addr {
	addr, _ := netip.ParseAddr(hostIP)
	return addr
}

func ParsePortMappings(values []string) ([]PortMapping, error) {
	mappings := make([]PortMapping, 0, len(values))
	for _, value := range values {
		parts := strings.Split(value, ":")
		if len(parts) != 3 {
			return nil, fmt.Errorf("port mapping %q must use hostIPv4:hostPort:containerPort", value)
		}
		ip := net.ParseIP(parts[0])
		if ip == nil || ip.To4() == nil {
			return nil, fmt.Errorf("port mapping %q requires an explicit IPv4 address", value)
		}
		host, err := parsePort(parts[1])
		if err != nil {
			return nil, fmt.Errorf("port mapping %q has invalid host port: %w", value, err)
		}
		containerPort, err := parsePort(parts[2])
		if err != nil {
			return nil, fmt.Errorf("port mapping %q has invalid container port: %w", value, err)
		}
		mappings = append(mappings, PortMapping{HostIP: ip.To4().String(), HostPort: host, ContainerPort: containerPort})
	}
	return mappings, nil
}

func parsePort(value string) (uint16, error) {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port == 0 {
		return 0, fmt.Errorf("must be between 1 and 65535")
	}
	return uint16(port), nil
}

type RunOptions struct {
	Memory     string
	CPUs       string
	Network    string
	WorkingDir string
	Env        map[string]string
	Ports      []PortMapping
}

type PoolConfig struct {
	Image         string
	OfficialImage bool
	Policy        ContainerPolicy
	IdleTimeout   time.Duration
	AutoPull      bool // Pull before a future on-demand creation, not before reuse.
	Owner         string
	StateDir      string
	ContainerName string
	// Prepared resource preflight belongs to this creation, never to reuse.
	memoryResolution *memoryResolution
}

type ContainerInfo struct {
	ID        string              `json:"id"`
	Image     string              `json:"image"`
	Status    string              `json:"status"`
	CreatedAt time.Time           `json:"created_at"`
	LastUsed  time.Time           `json:"last_used"`
	Active    int                 `json:"active"`
	Reclaim   *reclaim.Result     `json:"reclaim,omitempty"`
	Resources *ContainerResources `json:"resources,omitempty"`
}

type ContainerResources struct {
	CPUPercent              *float64   `json:"cpu_percent"`
	CPULimitCores           *float64   `json:"cpu_limit_cores"`
	MemoryUsedBytes         *uint64    `json:"memory_used_bytes"`
	MemoryLimitBytes        *uint64    `json:"memory_limit_bytes"`
	SampledAt               *time.Time `json:"sampled_at"`
	CPUUnavailableReason    string     `json:"cpu_unavailable_reason,omitempty"`
	MemoryUnavailableReason string     `json:"memory_unavailable_reason,omitempty"`
}

type EngineInfo struct {
	Version          string `json:"version"`
	APIVersion       string `json:"api_version"`
	OS               string `json:"os"`
	Arch             string `json:"arch"`
	Containers       int    `json:"containers"`
	Images           int    `json:"images"`
	CPUCount         int    `json:"cpu_count"`
	MemoryTotalBytes int64  `json:"memory_total_bytes"`
}
