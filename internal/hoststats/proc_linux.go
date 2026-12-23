//go:build linux

package hoststats

func platformCollector() collector {
	return func() collection { return readProc("/proc") }
}
