//go:build !linux

package reclaim

const platformSupported = false

func helperMain([]string) Result { return fail("unsupported", "platform_unsupported") }

func launch(string, string, string) (process, Result) {
	return nil, fail("unsupported", "platform_unsupported")
}

func launchRecovery(string, string, string) (process, Result) {
	return nil, fail("unsupported", "platform_unsupported")
}
