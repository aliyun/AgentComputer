package reclaim

import (
	"encoding/json"
	"os"
	"time"
)

// Main handles [host, containerID, owner], excluding Argument. The entrypoint
// must immediately os.Exit with the returned code in the dedicated process.
func Main(args []string) int {
	began := time.Now()
	r := helperMain(args)
	r.DurationMS = time.Since(began).Milliseconds()
	if json.NewEncoder(os.Stdout).Encode(r) != nil {
		return 1
	}
	if r.Status == "ok" || r.Status == "skipped" || r.Status == "partial" {
		return 0
	}
	return 1
}
