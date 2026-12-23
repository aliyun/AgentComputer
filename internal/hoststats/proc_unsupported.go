//go:build !linux

package hoststats

func platformCollector() collector {
	return func() collection {
		return collection{
			cpuReason:    ReasonUnsupportedPlatform,
			memoryReason: ReasonUnsupportedPlatform,
		}
	}
}
