package execution

// terminalResult merges only authenticated control facts. The owner's process
// exit status and stderr have deliberately no input to this function.
func terminalResult(result Result, final *message, released bool, reason, fault string) Result {
	confirmedStarted := result.Started != nil && *result.Started
	if final != nil {
		result.Started = final.Started
		result.ExitCode = final.ExitCode
		result.ErrorCode = final.ErrorCode
		if final.ErrorCode != nil && *final.ErrorCode == "output_incomplete" {
			result.OutputComplete = false
		}
		if confirmedStarted || final.ExitCode != nil {
			if final.Started != nil && !*final.Started {
				fault = "control_protocol_invalid"
			}
			result.Started = boolPtr(true)
		}
		if reason == "" {
			reason = final.TerminationReason
		}
	} else {
		if released && !confirmedStarted {
			result.Started = nil
		}
		if fault == "" {
			fault = "owner_lost"
		}
	}
	if reason == "" {
		reason = "engine_failure"
	}
	result.TerminationReason = reason
	switch reason {
	case "natural_exit":
		result.Status = "exited"
	case "execution_timeout":
		result.Status = "timeout"
	case "client_disconnected", "server_shutdown":
		result.Status = "cancelled"
	case "setup_failed":
		result.Status = "setup_error"
	default:
		result.Status = "runtime_error"
	}
	if fault == "startup_timeout" && !released && final != nil && final.Started != nil && !*final.Started {
		result.Status = "setup_error"
		result.TerminationReason = "setup_failed"
	} else if fault != "" {
		result.Status = "runtime_error"
	}
	if fault != "" {
		result.ErrorCode = stringPtr(fault)
	}
	if result.Status == "exited" && result.ErrorCode != nil {
		result.Status = "runtime_error"
	}
	if !result.OutputComplete {
		result.Status = "runtime_error"
		if result.ErrorCode == nil {
			result.ErrorCode = stringPtr("output_incomplete")
		}
	}
	if result.Status == "exited" && (result.Started == nil || !*result.Started || result.ExitCode == nil) {
		result.Status = "runtime_error"
		result.ErrorCode = stringPtr("owner_lost")
	}
	if result.Status == "setup_error" && (result.Started == nil || *result.Started) {
		result.Status = "runtime_error"
		result.ErrorCode = stringPtr("control_protocol_invalid")
	}
	if result.Started == nil {
		result.Status = "runtime_error"
	}
	if (result.Status == "runtime_error" || result.Status == "setup_error") && result.ErrorCode == nil {
		result.ErrorCode = stringPtr("engine_failure")
		if result.Status == "setup_error" {
			result.ErrorCode = stringPtr("setup_failed")
		}
	}
	if !result.CleanupComplete {
		result.Status = "runtime_error"
		result.ErrorCode = stringPtr("cleanup_incomplete")
	}
	return result
}
