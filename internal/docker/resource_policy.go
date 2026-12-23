package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"agentcomputer/internal/config"

	"github.com/moby/moby/api/types/container"
)

const memoryResolutionLabel = "agentcomputer.memory-resolution"
const minimumContainerMemory = 6 * 1024 * 1024

// The configured percentage remains in the policy digest. Its resolved limit
// and original capacity are persisted on the same container before Start.
// Recovery validates this snapshot, never today's possibly resized host.
// A zero-limit instance also marks a successful CPU-only preflight; it is not
// serialized for absolute-memory policies.
type memoryResolution struct {
	Memory     string `json:"memory"`
	TotalBytes int64  `json:"memory_total_bytes"`
	LimitBytes int64  `json:"memory_limit_bytes"`
}

func percentageMemoryBytes(value string, total int64) (int64, error) {
	if _, ok := config.MemoryPercentage(value); !ok {
		return 0, policyMismatch("Options.Memory")
	}
	if total <= 0 {
		return 0, fmt.Errorf("Docker total memory is unavailable; cannot resolve the Computer memory percentage")
	}
	// Rational arithmetic avoids overflow and rounding a limit past int64 or
	// past the reported capacity, even for 100% of a large host.
	percent, ok := new(big.Rat).SetString(strings.TrimSuffix(value, "%"))
	if !ok {
		return 0, policyMismatch("Options.Memory")
	}
	amount := new(big.Rat).Mul(percent, new(big.Rat).SetInt64(total))
	amount.Quo(amount, new(big.Rat).SetInt64(100))
	bytes := new(big.Int).Quo(amount.Num(), amount.Denom())
	if !bytes.IsInt64() || bytes.Int64() < minimumContainerMemory || bytes.Int64() > total {
		return 0, fmt.Errorf("Computer memory percentage must resolve to at least 6 MiB and at most Docker total memory")
	}
	return bytes.Int64(), nil
}

// resolveCreationResources is read-only and only called for a new environment
// or a confirmed replacement. Failure must not fall back to an unlimited cap.
func resolveCreationResources(ctx context.Context, cli dockerAPI, opts RunOptions) (*memoryResolution, error) {
	cpus, err := policyCPUs(opts.CPUs)
	if err != nil {
		return nil, err
	}
	percentage := strings.HasSuffix(opts.Memory, "%")
	if !percentage {
		if _, err := policyMemory(opts.Memory); err != nil {
			return nil, err
		}
	} else if _, ok := config.MemoryPercentage(opts.Memory); !ok {
		return nil, policyMismatch("Options.Memory")
	}
	if !percentage && cpus == 0 {
		return nil, nil
	}
	info, err := cli.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot read Docker capacity for Computer resource limits: %w", err)
	}
	if cpus > 0 {
		if info.NCPU <= 0 {
			return nil, fmt.Errorf("Docker CPU capacity is unavailable")
		}
		if float64(cpus)/1e9 > float64(info.NCPU) {
			return nil, fmt.Errorf("Computer CPU limit exceeds Docker capacity of %d cores", info.NCPU)
		}
	}
	if !percentage {
		// Also carry a successful CPU-only preflight through an immediate
		// replacement: do not introduce another capacity read after destruction.
		return &memoryResolution{Memory: opts.Memory}, nil
	}
	limit, err := percentageMemoryBytes(opts.Memory, info.MemTotal)
	if err != nil {
		return nil, err
	}
	return &memoryResolution{Memory: opts.Memory, TotalBytes: info.MemTotal, LimitBytes: limit}, nil
}

func (r *memoryResolution) validate(value string) error {
	if r == nil || r.Memory != value {
		return policyMismatch("Config.Labels.agentcomputer.memory-resolution")
	}
	limit, err := percentageMemoryBytes(value, r.TotalBytes)
	if err != nil || limit != r.LimitBytes {
		return policyMismatch("Config.Labels.agentcomputer.memory-resolution")
	}
	return nil
}

func (p ContainerPolicy) memoryLimit(info container.InspectResponse) (int64, error) {
	if !strings.HasSuffix(p.Options.Memory, "%") {
		return policyMemory(p.Options.Memory)
	}
	if info.Config == nil {
		return 0, policyMismatch("Config")
	}
	label := info.Config.Labels[memoryResolutionLabel]
	if len(label) == 0 || len(label) > 1024 {
		return 0, policyMismatch("Config.Labels.agentcomputer.memory-resolution")
	}
	var resolved memoryResolution
	if err := json.Unmarshal([]byte(label), &resolved); err != nil {
		return 0, policyMismatch("Config.Labels.agentcomputer.memory-resolution")
	}
	if err := resolved.validate(p.Options.Memory); err != nil {
		return 0, err
	}
	return resolved.LimitBytes, nil
}

func creationResourceOptions(opts RunOptions, resolved *memoryResolution, labels map[string]string) (RunOptions, error) {
	if !strings.HasSuffix(opts.Memory, "%") {
		return opts, nil
	}
	if err := resolved.validate(opts.Memory); err != nil {
		return RunOptions{}, err
	}
	data, err := json.Marshal(resolved)
	if err != nil {
		return RunOptions{}, err
	}
	labels[memoryResolutionLabel] = string(data)
	opts.Memory = strconv.FormatInt(resolved.LimitBytes, 10)
	return opts, nil
}
