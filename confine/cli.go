package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/aliyun/AgentComputer/confine/model"
	"github.com/aliyun/AgentComputer/confine/network/policy"
)

// configLauncherPrefix is the prefix the aliyun assist Launcher field uses to
// carry an isolation configuration ("isolation:<JSON>"). --config accepts a value
// with or without it, so a configuration validated through the cloud assistant
// can be pasted into the tool unchanged.
const configLauncherPrefix = "isolation:"

// options is the fully resolved command line.
type options struct {
	Isolation        model.IsolationConfig
	Script           string
	WorkingDirectory string
	Timeout          int
	BwrapPath        string
	LogFile          string
	Verbose          bool
	DryRun           bool
	ID               string
	NetworkPolicy    *policy.Policy
	CheckNetwork     bool
}

// stringList collects a repeatable path flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(value string) error {
	if value == "" {
		return fmt.Errorf("empty path")
	}
	*s = append(*s, value)
	return nil
}

type restrictedInputError struct {
	checkOnly bool
}

func (*restrictedInputError) Error() string { return "policy_invalid" }

// Flag diagnostics may contain attacker-controlled values. Keep them private
// until the invocation's error policy is known, with a fixed memory budget.
const flagOutputLimit = 8 * 1024

type flagOutput struct {
	data []byte
}

func (b *flagOutput) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := flagOutputLimit - len(b.data); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		b.data = append(b.data, p...)
	}
	return n, nil
}

// timeoutState is shared by -t and --timeout. Legacy modes kept flag.IntVar's
// base-0 syntax, so the first base-0 failure is retained and reported later as
// the same flag error once the network mode is known not to be restricted.
type timeoutState struct {
	value   *int
	raw     string
	errFlag string
	errRaw  string
	errText string
}

type timeoutFlag struct {
	name  string
	state *timeoutState
}

func (t *timeoutFlag) String() string {
	if t.state == nil || t.state.value == nil {
		return "0"
	}
	return strconv.Itoa(*t.state.value)
}

func (t *timeoutFlag) Set(value string) error {
	n, base0Err := strconv.ParseInt(value, 0, strconv.IntSize)
	if base0Err != nil {
		// Only defer base-0/decimal ambiguity such as 08; anything decimal
		// parsing also rejects remains an immediate flag error.
		var err error
		n, err = strconv.ParseInt(value, 10, strconv.IntSize)
		if err != nil {
			return legacyNumError(base0Err)
		}
		if t.state.errFlag == "" {
			t.state.errFlag, t.state.errRaw, t.state.errText = t.name, value, legacyNumError(base0Err).Error()
		}
	}
	*t.state.value = int(n)
	t.state.raw = value
	return nil
}

// legacyNumError matches the messages flag.IntVar produced.
func legacyNumError(err error) error {
	if errors.Is(err, strconv.ErrRange) {
		return errors.New("value out of range")
	}
	return errors.New("parse error")
}

// restrictedFlagsRequested mirrors flag's lexical rules, using its registry so
// values of ordinary flags cannot accidentally request strict diagnostics.
// Unknown flags do not hide a later strict flag on a malformed invocation.
func restrictedFlagsRequested(fs *flag.FlagSet, argv []string) (strict, check bool) {
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" || len(arg) < 2 || arg[0] != '-' {
			break
		}
		name := arg[1:]
		if name[0] == '-' {
			name = name[1:]
		}
		name, value, hasValue := strings.Cut(name, "=")
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		boolFlag, isBool := f.Value.(interface{ IsBoolFlag() bool })
		if !hasValue && !(isBool && boolFlag.IsBoolFlag()) {
			if i+1 == len(argv) {
				// Even a missing policy value requests code-only diagnostics.
				if name == "network-policy" {
					strict = true
				}
				break
			}
			i++
			value = argv[i]
		}
		switch name {
		case "network":
			strict = strict || value == model.NetworkModeRestricted
		case "network-policy":
			strict = true
		case "check-network":
			// A malformed value is treated as a check request; only an explicit
			// false opts out.
			if parsed, err := strconv.ParseBool(value); !hasValue || err != nil || parsed {
				strict, check = true, true
			}
		case "config":
			strict = strict || configRequestsRestricted(value)
		}
	}
	return strict, check
}

// Decode fields incrementally: a malformed later field must not expose secrets
// when an inline or already-read config has declared restricted networking.
func configRequestsRestricted(value string) bool {
	value = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(value), configLauncherPrefix))
	decoder := json.NewDecoder(strings.NewReader(value))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return false
	}
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return false
		}
		var field json.RawMessage
		if err := decoder.Decode(&field); err != nil {
			return false
		}
		name, _ := token.(string)
		if strings.EqualFold(name, "Networks") {
			var mode string
			if json.Unmarshal(field, &mode) == nil && mode == model.NetworkModeRestricted {
				return true
			}
		}
	}
	return false
}

const usageText = `confine — run a script with local bubblewrap isolation (Linux only)

Usage:
  confine [flags] -c <script>
  confine [flags] -f <script-file>
  confine [flags] -- <command> [args...]
  confine [flags]                        # script read from stdin

Isolation configuration flags (mirroring the IsolationConfig fields):
  --network <mode>           unshare (default), share, or restricted
                              share uses the host network and is NOT a security
                              boundary; restricted requires a policy and helper
  --network-policy @file     version 1 domain policy JSON (restricted only, 64 KiB)
  --check-network            create and clean a real restricted probe; no script
                              executes; emit versioned JSON availability result
  --ro-bind <path>            mount a host path read-only into the isolated environment
                              (repeatable, maps to ReadonlyPaths)
  --bind <path>               mount a host path read-write into the isolated environment
                              (repeatable, maps to WritablePaths)
  --hide <path>               do not mount this path separately (repeatable)
                              cannot mask a child of an already mounted parent
  --config <json>             whole IsolationConfig as JSON; also accepts the
                              "isolation:{...}" Launcher form and @file to read it
                              from a file. Individual flags above override
                              (--network) or extend (path flags) it.

Script and execution flags:
  -c, --command <script>      inline script content
  -f, --script <file>         read the script from a file
  -w, --workdir <path>        working directory; bind-mounted at the same path
                              inside the isolated environment. Default: a private temporary
                              directory mapped to /workspace
  -t, --timeout <seconds>     old modes: 0 = no limit; restricted: default 120,
                              explicitly specified values must be positive
      --bwrap <path>          explicit path, then $CONFINE_BWRAP, then bwrap next
                              to this binary, then $PATH
      --dry-run               print the bwrap command line instead of running it
      --id <name>             label used for the temporary directory and logs

Diagnostics:
  -L, --log-file <path>       append diagnostics to a file instead of stderr
  -v, --verbose               verbose diagnostics on stderr
      --version               print the version and exit
  -h, --help                  print this help and exit

Paths must be absolute. ReadonlyPaths and WritablePaths may not overlap, hidden
paths may not also be mounted, and /proc, /dev, /tmp, /run and /workspace are
reserved by the mandatory isolation.

Exit status: the script's own exit code; 124 on timeout; 125 on an isolation-level
failure (reported on stderr as "confine: <SubCode>: ..."); 2 on a usage error.
`

// parseFlags resolves the command line into options. It returns (nil, nil) when
// the invocation only asked for --help or --version.
func parseFlags(argv []string, stderr io.Writer) (opts *options, err error) {
	var output flagOutput
	fs := flag.NewFlagSet("confine", flag.ContinueOnError)
	fs.SetOutput(&output)
	fs.Usage = func() { fmt.Fprint(&output, usageText) }

	var (
		network      string
		readonly     stringList
		writable     stringList
		hidden       stringList
		configValue  string
		command      string
		scriptFile   string
		workingDir   string
		timeout      int
		bwrapPath    string
		logFile      string
		verbose      bool
		dryRun       bool
		showVersion  bool
		id           string
		policyFiles  stringList
		checkNetwork bool
	)

	fs.StringVar(&network, "network", "", "network mode: unshare|share|restricted")
	fs.Var(&policyFiles, "network-policy", "restricted domain policy @file (exactly one)")
	fs.BoolVar(&checkNetwork, "check-network", false, "probe restricted isolation without running a script")
	fs.Var(&readonly, "ro-bind", "host path mounted read-only (repeatable)")
	fs.Var(&writable, "bind", "host path mounted read-write (repeatable)")
	fs.Var(&hidden, "hide", "host path kept invisible inside the isolated environment (repeatable)")
	fs.StringVar(&configValue, "config", "", "whole IsolationConfig as JSON, isolation:<JSON> or @file")
	fs.StringVar(&command, "c", "", "inline script content")
	fs.StringVar(&command, "command", "", "inline script content")
	fs.StringVar(&scriptFile, "f", "", "read the script from a file")
	fs.StringVar(&scriptFile, "script", "", "read the script from a file")
	fs.StringVar(&workingDir, "w", "", "working directory inside and outside the isolation")
	fs.StringVar(&workingDir, "workdir", "", "working directory inside and outside the isolation")
	timeoutState := &timeoutState{value: &timeout}
	fs.Var(&timeoutFlag{name: "t", state: timeoutState}, "t", "timeout in seconds (restricted default 120)")
	fs.Var(&timeoutFlag{name: "timeout", state: timeoutState}, "timeout", "timeout in seconds (restricted default 120)")
	fs.StringVar(&bwrapPath, "bwrap", "", "path to the bwrap executable")
	fs.StringVar(&logFile, "L", "", "append diagnostics to this file")
	fs.StringVar(&logFile, "log-file", "", "append diagnostics to this file")
	fs.BoolVar(&verbose, "v", false, "verbose diagnostics on stderr")
	fs.BoolVar(&verbose, "verbose", false, "verbose diagnostics on stderr")
	fs.BoolVar(&dryRun, "dry-run", false, "print the bwrap command line instead of running it")
	fs.BoolVar(&showVersion, "version", false, "print the version and exit")
	fs.StringVar(&id, "id", "run", "label used for the temporary directory and logs")

	strict, checkOnly := restrictedFlagsRequested(fs, argv)
	defer func() {
		if err != nil && !errors.Is(err, flag.ErrHelp) && strict {
			err = &restrictedInputError{checkOnly: checkOnly}
			return
		}
		if len(output.data) != 0 {
			stderr.Write(output.data)
		}
	}()
	if err := fs.Parse(argv); err != nil {
		return nil, err
	}
	checkOnly = checkNetwork
	strict = strict || checkNetwork
	provided := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { provided[f.Name] = true })
	legacyTimeoutError := func() error {
		err := fmt.Errorf("invalid value %q for flag -%s: %s", timeoutState.errRaw, timeoutState.errFlag, timeoutState.errText)
		fmt.Fprintln(&output, err)
		fs.Usage()
		return err
	}
	if showVersion {
		if !strict && timeoutState.errFlag != "" {
			return nil, legacyTimeoutError()
		}
		fmt.Fprintln(&output, version)
		return nil, nil
	}

	var isolation model.IsolationConfig
	configData := ""
	if configValue != "" {
		configData, err = readConfigValue(configValue)
		if err == nil {
			strict = strict || configRequestsRestricted(configData)
		}
	}
	if err == nil {
		isolation, err = resolveIsolationConfig(configData, network, readonly, writable, hidden)
		strict = strict || isolation.Networks == model.NetworkModeRestricted
	}
	restricted := err == nil && isolation.Networks == model.NetworkModeRestricted
	// A legacy invocation failed on a base-0 timeout before reading --config.
	if !restricted && timeoutState.errFlag != "" {
		return nil, legacyTimeoutError()
	}
	if err != nil {
		return nil, err
	}

	var networkPolicy *policy.Policy
	if restricted || len(policyFiles) > 0 || checkNetwork {
		if configData != "" {
			fields, err := policy.StrictObject([]byte(configData), []string{"Networks", "ReadonlyPaths", "WritablePaths", "HiddenPaths"})
			if err != nil {
				return nil, fmt.Errorf("policy_invalid: invalid --config")
			}
			for name, value := range fields {
				if strings.TrimSpace(string(value)) == "null" {
					return nil, fmt.Errorf("policy_invalid: null --config field %s", name)
				}
			}
		}
		if !restricted || len(policyFiles) != 1 {
			return nil, fmt.Errorf("policy_invalid: restricted requires exactly one --network-policy @file; policy and --check-network require restricted")
		}
		networkPolicy, err = readNetworkPolicy(policyFiles[0])
		if err != nil {
			return nil, err
		}
		if timeoutState.raw == "" {
			timeout = 120
		} else {
			for _, c := range timeoutState.raw {
				if c < '0' || c > '9' {
					return nil, fmt.Errorf("policy_invalid: restricted --timeout must be a positive integer")
				}
			}
			timeout, err = strconv.Atoi(timeoutState.raw)
			if err != nil || timeout <= 0 || int64(timeout) > int64(^uint64(0)>>1)/int64(1000000000) {
				return nil, fmt.Errorf("policy_invalid: restricted --timeout must be a positive integer in duration range")
			}
		}
		if checkNetwork && (provided["c"] || provided["command"] || provided["f"] || provided["script"] || len(fs.Args()) != 0 || dryRun) {
			return nil, fmt.Errorf("policy_invalid: --check-network cannot execute a script or combine with --dry-run")
		}
	}

	var script string
	if !checkNetwork {
		script, err = resolveScript(command, scriptFile, fs.Args())
		if err != nil {
			return nil, err
		}
	}
	if timeout < 0 {
		return nil, fmt.Errorf("--timeout must not be negative")
	}

	return &options{
		Isolation:        isolation,
		Script:           script,
		WorkingDirectory: workingDir,
		Timeout:          timeout,
		BwrapPath:        bwrapPath,
		LogFile:          logFile,
		Verbose:          verbose,
		DryRun:           dryRun,
		ID:               id,
		NetworkPolicy:    networkPolicy,
		CheckNetwork:     checkNetwork,
	}, nil
}

func readNetworkPolicy(value string) (*policy.Policy, error) {
	if !strings.HasPrefix(value, "@") || len(value) == 1 {
		return nil, fmt.Errorf("policy_invalid: --network-policy requires @file")
	}
	file, err := os.OpenFile(value[1:], os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("policy_invalid: cannot open network policy")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("policy_invalid: network policy must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, 65537))
	if err != nil || len(data) > 65536 {
		return nil, fmt.Errorf("policy_invalid: unreadable or oversized network policy")
	}
	parsed, err := policy.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("policy_invalid: invalid network policy")
	}
	return parsed, nil
}

// resolveIsolationConfig merges the already-read --config JSON document with the
// individual flags: --network overrides the network mode, while the path flags
// extend the corresponding lists.
func resolveIsolationConfig(configData, network string, readonly, writable, hidden stringList) (model.IsolationConfig, error) {
	var config model.IsolationConfig

	if configData != "" {
		if err := json.Unmarshal([]byte(configData), &config); err != nil {
			return config, fmt.Errorf("--config is not a valid IsolationConfig JSON document: %w", err)
		}
	}

	if network != "" {
		config.Networks = network
	}
	config.ReadonlyPaths = append(config.ReadonlyPaths, readonly...)
	config.WritablePaths = append(config.WritablePaths, writable...)
	config.HiddenPaths = append(config.HiddenPaths, hidden...)

	return config, nil
}

// readConfigValue returns the JSON document behind a --config value, accepting
// the raw JSON, the "isolation:<JSON>" Launcher form and "@file".
func readConfigValue(value string) (string, error) {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "@") {
		content, err := os.ReadFile(value[1:])
		if err != nil {
			return "", fmt.Errorf("read --config file failed: %w", err)
		}
		value = strings.TrimSpace(string(content))
	}
	value = strings.TrimSpace(strings.TrimPrefix(value, configLauncherPrefix))
	if value == "" {
		return "", fmt.Errorf("--config is empty")
	}
	return value, nil
}

// resolveScript determines the script to run inside the isolated environment. Exactly one
// source may be given: -c, -f, trailing arguments, or stdin when none of them
// is present.
func resolveScript(command, scriptFile string, args []string) (string, error) {
	sources := 0
	for _, given := range []bool{command != "", scriptFile != "", len(args) > 0} {
		if given {
			sources++
		}
	}
	if sources > 1 {
		return "", fmt.Errorf("give the script only once: -c, -f or trailing arguments")
	}

	switch {
	case command != "":
		return command, nil
	case scriptFile != "":
		content, err := os.ReadFile(scriptFile)
		if err != nil {
			return "", fmt.Errorf("read script file failed: %w", err)
		}
		return string(content), nil
	case len(args) > 0:
		return commandLineScript(args), nil
	}

	content, err := io.ReadAll(os.Stdin)
	if err != nil {
		return "", fmt.Errorf("read script from stdin failed: %w", err)
	}
	if len(strings.TrimSpace(string(content))) == 0 {
		return "", fmt.Errorf("no script given: use -c, -f, trailing arguments or stdin")
	}
	return string(content), nil
}

// commandLineScript turns trailing arguments into a one-line shell script. Each
// argument is single-quoted so that spaces and shell metacharacters in an
// argument are passed through literally instead of being re-interpreted.
func commandLineScript(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, "'"+strings.ReplaceAll(arg, "'", `'\''`)+"'")
	}
	return strings.Join(quoted, " ") + "\n"
}
