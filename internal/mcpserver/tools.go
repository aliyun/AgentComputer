package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/execopts"
	"agentcomputer/internal/executor"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// shellRunner and codeRunner describe the minimal executor surface the tool
// handlers depend on, which keeps the handlers testable in isolation.
type shellRunner interface {
	RunWithOptions(ctx context.Context, command string, timeout time.Duration, options execopts.Options) (*executor.ExecResult, error)
}

type codeRunner interface {
	RunWithOptions(ctx context.Context, language, code string, timeout time.Duration, options execopts.Options) (*executor.ExecResult, error)
}

// Built-in execution tool names. Declared as constants so the admin console can
// attribute tools to their source without guessing from name prefixes.
const (
	ToolNameShell     = "run_shell_cmd"
	ToolNameCode      = "run_code"
	ToolNameLanguages = "get_supported_languages"
)

// BuiltinExecToolNames returns the tools registered by RegisterShellTool,
// RegisterCodeTool and RegisterLanguagesTool. Filesystem tools are not included:
// their names come from configuration, so callers treat any remaining built-in
// tool as a filesystem tool.
func BuiltinExecToolNames() []string {
	return []string{ToolNameShell, ToolNameCode, ToolNameLanguages, ToolNameSecrets}
}

const BashDescription = `Executes a bash command in a new process for each call.

Usage:
  - command: Required. The bash command to execute.
  - timeout: Optional. Timeout in seconds (max 600s, default 120s).

Notes:
  - Each request has independent timeout and cancellation; cancelling one request does not cancel others. This is not a persistent shell session: cd/export do not carry over between calls.
  - Docker mode uses one persistent computer shared by shell, all run_code languages, and computer-backed MCP tools.
  - Calls execute concurrently with no application-level execution-count limit, as in local mode.
  - Persistent computer files and installed dependencies are shared for its lifetime; callers must coordinate concurrent writes to shared files and mounts.
  - memory/cpus are budgets for the whole shared computer. idle_timeout never freezes it while tracked shell, code, or computer-backed MCP calls are active.
  - Quote file paths containing spaces with double quotes.
  - Use ';' or '&&' to chain multiple commands (no newlines).
  - Output exceeding 30000 bytes per stream will be truncated.
  - Prefer absolute paths over cd commands.` + "\n\n" + execResultDescription

const execResultDescription = `Results:
  - Text starts with exit_code: N, followed by stdout and stderr. structuredContent contains stdout, stderr, and exit_code.
  - exit_code 0 means success; a nonzero exit_code sets IsError (the MCP isError field) to true, even when stdout and stderr are empty.
  - Server execution timeouts return exit_code 124 with a timeout diagnostic and partial output; side effects may remain.
  - A client-side waiting timeout does not mean execution failed or stopped. Check the execution outcome before retrying; do not blindly rerun commands or code with side effects.`

// Keep the exit status visible even to clients that hide metadata.
func buildMCPResult(result *executor.ExecResult) *mcp.CallToolResult {
	text := fmt.Sprintf("exit_code: %d\n<stdout>\n%s\n</stdout>\n<stderr>\n%s\n</stderr>", result.ExitCode, result.Stdout, result.Stderr)
	toolResult := mcp.NewToolResultStructured(result, text)
	toolResult.IsError = result.ExitCode != 0
	toolResult.Meta = &mcp.Meta{
		AdditionalFields: map[string]any{
			"stderr": result.Stderr,
			"stdout": result.Stdout,
			"exit":   result.ExitCode,
		},
	}
	return toolResult
}

func shellToolHandler(exec shellRunner) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		command, err := request.RequireString("command")
		if err != nil {
			return invalidToolArgument(ctx, "command parameter is required and must be a string"), nil
		}

		timeout := executor.DefaultShellTimeout
		if timeoutSec := request.GetFloat("timeout", 0); timeoutSec > 0 {
			timeout = time.Duration(timeoutSec) * time.Second
		}
		audit.ExecutionInput(ctx, command, toolHasSecretRefs(request))
		options, optionErr := toolExecOptions(request, execopts.Shell)
		if optionErr != nil {
			return invalidToolArgument(ctx, optionErr.Error()), nil
		}
		auditToolOptions(ctx, options)
		audit.Update(ctx, func(e *audit.Event) {
			e.Details["timeout_seconds"] = timeout.Seconds()
			e.ExecutionMode = executionMode(exec)
		})

		result, runErr := exec.RunWithOptions(ctx, command, timeout, options)
		if runErr != nil {
			audit.Outcome(ctx, audit.Failure, callErrorType(runErr, "execution_failed"))
			return executionToolError(ctx, runErr, options.SecretSensitive), nil
		}
		audit.Exec(ctx, result.ExitCode, executionMode(exec))
		return buildMCPResult(result), nil
	}
}

func RegisterShellTool(s *server.MCPServer, exec *executor.ShellExecutor) {
	s.AddTool(shellTool(), shellToolHandler(exec))
}

func shellTool() mcp.Tool {
	return mcp.NewTool(ToolNameShell,
		mcp.WithDescription(BashDescription+"\n\n"+secretsUsageDescription),
		mcp.WithString("command",
			mcp.Required(),
			mcp.Description("The command to execute"),
		),
		mcp.WithNumber("timeout",
			mcp.Description("Optional timeout in seconds"),
			mcp.Min(0),
			mcp.Max(600),
		),
		mcp.WithString("cwd", mcp.Description("Optional absolute working directory for this process")),
		mcp.WithObject("env", mcp.Description("Ordinary environment overrides"), mcp.AdditionalProperties(map[string]any{"type": "string"})),
		mcp.WithObject("secrets", mcp.Description("Environment variable to Secret name references, never real keys"), mcp.AdditionalProperties(map[string]any{"type": "string"})),
		mcp.WithOutputSchema[executor.ExecResult](),
	)
}

func codeToolHandler(exec codeRunner) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		language, err := request.RequireString("language")
		if err != nil {
			return invalidToolArgument(ctx, "language parameter is required and must be a string"), nil
		}

		code, err := request.RequireString("code")
		if err != nil {
			return invalidToolArgument(ctx, "code parameter is required and must be a string"), nil
		}

		timeout := executor.DefaultCodeTimeout
		if timeoutSec := request.GetFloat("timeout", 0); timeoutSec > 0 {
			timeout = time.Duration(timeoutSec) * time.Second
		}
		audit.ExecutionInput(ctx, code, toolHasSecretRefs(request))
		options, optionErr := toolExecOptions(request, execopts.Code)
		if optionErr != nil {
			return invalidToolArgument(ctx, optionErr.Error()), nil
		}
		auditToolOptions(ctx, options)
		audit.Update(ctx, func(e *audit.Event) {
			e.Details["language"], e.Details["timeout_seconds"] = language, timeout.Seconds()
			e.ExecutionMode = executionMode(exec)
		})

		result, runErr := exec.RunWithOptions(ctx, language, code, timeout, options)
		if runErr != nil {
			audit.Outcome(ctx, audit.Failure, callErrorType(runErr, "execution_failed"))
			return executionToolError(ctx, runErr, options.SecretSensitive), nil
		}
		audit.Exec(ctx, result.ExitCode, executionMode(exec))
		return buildMCPResult(result), nil
	}
}

func RegisterCodeTool(s *server.MCPServer, exec *executor.CodeExecutor) {
	s.AddTool(codeTool(exec.Description()), codeToolHandler(exec))
}

func codeDescription(description string) string {
	return description + "\n\n" + execResultDescription + "\n\n" + secretsUsageDescription
}

func codeTool(description string) mcp.Tool {
	return mcp.NewTool(ToolNameCode,
		mcp.WithDescription(codeDescription(description)),
		mcp.WithString("language",
			mcp.Required(),
			mcp.Description("Programming language to use"),
		),
		mcp.WithString("code",
			mcp.Required(),
			mcp.Description("Source code to execute"),
		),
		mcp.WithNumber("timeout",
			mcp.Description("Optional timeout in seconds"),
			mcp.Min(0),
			mcp.Max(300),
		),
		mcp.WithString("cwd", mcp.Description("Optional absolute working directory for this process")),
		mcp.WithObject("env", mcp.Description("Ordinary environment overrides"), mcp.AdditionalProperties(map[string]any{"type": "string"})),
		mcp.WithObject("secrets", mcp.Description("Environment variable to Secret name references, never real keys"), mcp.AdditionalProperties(map[string]any{"type": "string"})),
		mcp.WithOutputSchema[executor.ExecResult](),
	)
}

func languagesToolHandler(detector *executor.LanguageDetector) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return languagesToolResult(ctx, detector.Inventory())
	}
}

func languagesToolResult(ctx context.Context, inventory executor.LanguageInventory) (*mcp.CallToolResult, error) {
	names := inventory.Names()
	jsonBytes, err := json.Marshal(names)
	if err != nil {
		audit.Outcome(ctx, audit.Failure, "serialization_failed")
		return mcp.NewToolResultError("failed to serialize languages: " + err.Error()), nil
	}
	audit.Outcome(ctx, audit.Success, "")
	audit.Update(ctx, func(e *audit.Event) { e.Details["count"] = len(names) })
	return mcp.NewToolResultStructured(inventory, string(jsonBytes)), nil
}

func languagesTool() mcp.Tool {
	return mcp.NewTool(ToolNameLanguages,
		mcp.WithDescription(`Returns the detected run_code languages in the current execution environment.
This read-only lookup does not start or wake a Computer or run detection. An empty list can indicate pending detection, no supported interpreters, or a detection failure; see status in the structured result.`),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithOutputSchema[executor.LanguageInventory](),
	)
}

func RegisterLanguagesTool(s *server.MCPServer, detector *executor.LanguageDetector) {
	s.AddTool(languagesTool(), languagesToolHandler(detector))
	log.Printf("[languages] detected: %v", detector.DetectNames())
}
