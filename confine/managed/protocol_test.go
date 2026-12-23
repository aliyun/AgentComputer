package managed

import (
	"encoding/json"
	"strings"
	"testing"
)

func validSpecJSON() string {
	return `{"protocolVersion":1,"executionId":"unit-test","backend":"local-restricted","effectiveSpec":{"type":"local-restricted","filesystem":{"readOnly":[],"readWrite":[],"hidden":[]},"network":{"mode":"unshare"}},"workdir":"/private/work","stagingDir":"/private/stage","controlDir":"/private/control","bwrapPath":"/usr/bin/bwrap","executionTimeoutMillis":30000,"workload":{"argv":["/bin/sh","/.confine/staging/source.sh"],"cwd":"/workspace","env":{"VALUE":"literal $(touch /x)\nquote'"}}}`
}

func TestSpecRoundtrip(t *testing.T) {
	spec, err := ParseSpec([]byte(validSpecJSON()))
	if err != nil {
		t.Fatal(err)
	}
	if spec.Workload.Env["VALUE"] != "literal $(touch /x)\nquote'" || spec.WorkdirFD != 0 {
		t.Fatal("lost literal or default FD semantics")
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSpec(data); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"share", "restricted"} {
		input := strings.Replace(validSpecJSON(), `"mode":"unshare"`, `"mode":"`+mode+`"`, 1)
		if mode == "restricted" {
			input = strings.Replace(input, `"mode":"restricted"`, `"mode":"restricted","policy":{"version":1}`, 1)
		}
		if _, err := ParseSpec([]byte(input)); err != nil {
			t.Fatal(mode, err)
		}
	}
}

func TestSpecStrictFailures(t *testing.T) {
	changes := [][2]string{
		{`"protocolVersion":1`, `"protocolVersion":1,"protocolVersion":1`},
		{`"protocolVersion":1`, `"ProtocolVersion":1`},
		{`"protocolVersion":1`, `"protocolVersion":1.0`},
		{`"protocolVersion":1`, `"protocolVersion":true`},
		{`"backend":"local-restricted"`, `"backend":"docker"`},
		{`"readOnly":[]`, `"readOnly":null`},
		{`"readOnly":[]`, `"readOnly":["relative"]`},
		{`"readOnly":[]`, `"readOnly":["/a","/a/."]`},
		{`"hidden":[]`, `"hidden":[],"unknown":0`},
		{`"mode":"unshare"`, `"mode":"share","policy":{}`},
		{`"mode":"unshare"`, `"mode":"restricted"`},
		{`"mode":"unshare"`, `"mode":"restricted","policy":{"version":1,"allow":[{"host":"example.com","ports":[]}]}`},
		{`"executionTimeoutMillis":30000`, `"executionTimeoutMillis":0`},
		{`"executionTimeoutMillis":30000`, `"executionTimeoutMillis":600001`},
		{`"executionTimeoutMillis":30000`, `"executionTimeoutMillis":3e4`},
		{`"cwd":"/workspace"`, `"cwd":null`},
		{`"argv":["/bin/sh","/.confine/staging/source.sh"]`, `"argv":["/bin/sh",null]`},
		{`"argv":["/bin/sh","/.confine/staging/source.sh"]`, `"argv":[]`},
		{`"env":{"VALUE":"literal $(touch /x)\nquote'"}`, `"env":{"VALUE":null}`},
		{`"env":{"VALUE":"literal $(touch /x)\nquote'"}`, `"env":{"HTTP_PROXY":"x"}`},
		{`"env":{"VALUE":"literal $(touch /x)\nquote'"}`, `"env":{"VALUE":"\ud800"}`},
		{`"workdir":"/private/work"`, `"workdir":"/private/work","workdirFD":4`},
		{`"workdir":"/private/work"`, `"workdir":"/private/work","workdirFD":null`},
	}
	for _, change := range changes {
		input := strings.Replace(validSpecJSON(), change[0], change[1], 1)
		if input == validSpecJSON() {
			t.Fatalf("bad fixture: %s", change[0])
		}
		if _, err := ParseSpec([]byte(input)); err == nil {
			t.Errorf("accepted %s", change[1])
		}
	}
	for _, input := range []string{validSpecJSON() + ` {}`, strings.Replace(validSpecJSON(), "unit-test", "\xff", 1), strings.Repeat(" ", MaxSpecBytes) + validSpecJSON()} {
		if _, err := ParseSpec([]byte(input)); err == nil {
			t.Fatal("accepted invalid JSON envelope")
		}
	}
}

func TestSpecManagementRootFDGroup(t *testing.T) {
	group := `,"stateDir":"/private/state","runtimeDir":"/private/runtime","stateDirFD":7,"runtimeDirFD":8`
	input := strings.TrimSuffix(validSpecJSON(), "}") + group + "}"
	spec, err := ParseSpec([]byte(input))
	if err != nil || spec.StateDir != "/private/state" || spec.RuntimeDir != "/private/runtime" || spec.StateDirFD != 7 || spec.RuntimeDirFD != 8 {
		t.Fatalf("complete management root group: %+v, %v", spec, err)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSpec(data); err != nil {
		t.Fatal("management group roundtrip", err)
	}
	withAllocationFDs := strings.TrimSuffix(input, "}") + `,"workdirFD":4,"stagingFD":5,"controlDirFD":6}`
	if _, err := ParseSpec([]byte(withAllocationFDs)); err != nil {
		t.Fatal("service FD layout", err)
	}
	fields := []string{`"stateDir":"/private/state"`, `"runtimeDir":"/private/runtime"`, `"stateDirFD":7`, `"runtimeDirFD":8`}
	for mask := 1; mask < 15; mask++ {
		partial := strings.TrimSuffix(validSpecJSON(), "}")
		for i, field := range fields {
			if mask&(1<<i) != 0 {
				partial += "," + field
			}
		}
		if _, err := ParseSpec([]byte(partial + "}")); err == nil {
			t.Fatalf("accepted partial management group mask=%d", mask)
		}
	}
	changes := [][2]string{
		{`"stateDir":"/private/state"`, `"stateDir":null`},
		{`"runtimeDir":"/private/runtime"`, `"runtimeDir":null`},
		{`"stateDirFD":7`, `"stateDirFD":null`},
		{`"runtimeDirFD":8`, `"runtimeDirFD":null`},
		{`"stateDir":"/private/state"`, `"stateDir":"relative"`},
		{`"runtimeDir":"/private/runtime"`, `"runtimeDir":""`},
		{`"runtimeDir":"/private/runtime"`, `"runtimeDir":"relative"`},
		{`"stateDirFD":7`, `"stateDirFD":0`},
		{`"stateDirFD":7`, `"stateDirFD":4`},
		{`"stateDirFD":7`, `"stateDirFD":8`},
		{`"runtimeDirFD":8`, `"runtimeDirFD":0`},
		{`"runtimeDirFD":8`, `"runtimeDirFD":7`},
		{`"runtimeDirFD":8`, `"runtimeDirFD":"8"`},
		{`"stateDirFD":7`, `"stateDirFD":7.0`},
		{`"stateDirFD":7`, `"stateDirFD":7,"stateDirFD":7`},
		{`"stateDirFD":7`, `"StateDirFD":7`},
	}
	for _, change := range changes {
		if _, err := ParseSpec([]byte(strings.Replace(input, change[0], change[1], 1))); err == nil {
			t.Errorf("accepted %s", change[1])
		}
	}
}

func TestEnvBudgetsAndReservedNames(t *testing.T) {
	for _, name := range []string{"PATH", "HOME", "PWD", "TMPDIR", "GOTMPDIR", "GOCACHE", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "NO_PROXY", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "ENV", "BASH_ENV", "bad-name"} {
		if ValidateEnv(map[string]string{name: "x"}) == nil {
			t.Fatal(name)
		}
	}
	if ValidateEnv(map[string]string{"path": "", "Value": "\n'$(x)"}) != nil {
		t.Fatal("rejected case-sensitive literal values")
	}
	if ValidateEnv(map[string]string{"VALUE": strings.Repeat("x", 8193)}) == nil {
		t.Fatal("value budget")
	}
	env := map[string]string{}
	for i := 0; i < 5; i++ {
		env[strings.Repeat("A", i+1)] = strings.Repeat("x", 8192)
	}
	if ValidateEnv(env) == nil {
		t.Fatal("aggregate budget")
	}
}

func TestMessagesExplicitFinalFacts(t *testing.T) {
	no, yes, exit := false, true, 125
	for _, msg := range []Message{
		NewMessage("ready", "id"), NewMessage("heartbeat", "id"),
		{Type: "exited", ProtocolVersion: 1, ExecutionID: "id", Started: &yes, ExitCode: &exit, TerminationReason: "natural_exit"},
		{Type: "exited", ProtocolVersion: 1, ExecutionID: "id", Started: &yes, ExitCode: &exit, TerminationReason: "execution_timeout"},
		{Type: "finished", ProtocolVersion: 1, ExecutionID: "id", Started: &yes, ExitCode: &exit, TerminationReason: "natural_exit", CleanupComplete: true},
		{Type: "finished", ProtocolVersion: 1, ExecutionID: "id", Started: &no, TerminationReason: "execution_timeout", CleanupComplete: true},
	} {
		data, _ := json.Marshal(msg)
		if _, err := ParseMessage(data); err != nil {
			t.Fatal(string(data), err)
		}
		if msg.Type == "finished" && !strings.Contains(string(data), `"errorCode":null`) {
			t.Fatal("missing explicit null")
		}
	}
	bad := []string{
		`{"type":"exited","protocolVersion":1,"executionId":"id","started":true,"exitCode":null,"terminationReason":"natural_exit"}`,
		`{"type":"exited","protocolVersion":1,"executionId":"id","started":false,"exitCode":0,"terminationReason":"natural_exit"}`,
		`{"type":"exited","protocolVersion":1,"executionId":"id","started":true,"exitCode":256,"terminationReason":"natural_exit"}`,
		`{"type":"exited","protocolVersion":1,"executionId":"id","started":true,"exitCode":0,"terminationReason":"setup_failed"}`,
		`{"type":"exited","protocolVersion":1,"executionId":"id","started":true,"exitCode":0,"terminationReason":"natural_exit","cleanupComplete":true}`,
		`{"type":"exited","protocolVersion":1,"executionId":"id","started":true,"exitCode":0,"terminationReason":"natural_exit","errorCode":"cleanup_incomplete"}`,
		`{"type":"finished","protocolVersion":1,"executionId":"id"}`,
		`{"type":"start","ProtocolVersion":1,"executionId":"id"}`,
		`{"type":"start","protocolVersion":1,"executionId":"id","type":"cancel"}`,
		`{"type":"heartbeat","protocolVersion":1,"executionId":"id","cleanupComplete":null}`,
		`{"type":"started","protocolVersion":1,"executionId":"id","started":false}`,
		`{"type":"cancel","protocolVersion":1,"executionId":"id","terminationReason":"natural_exit"}`,
		`{"type":"finished","protocolVersion":1,"executionId":"id","started":false,"exitCode":0,"terminationReason":"setup_failed","errorCode":null,"cleanupComplete":true}`,
		`{"type":"finished","protocolVersion":1,"executionId":"id","started":null,"exitCode":null,"terminationReason":"execution_timeout","errorCode":null,"cleanupComplete":true}`,
		`{"type":"finished","protocolVersion":1,"executionId":"id","started":true,"exitCode":0,"terminationReason":"setup_failed","errorCode":"workload_setup_failed","cleanupComplete":true}`,
		`{"type":"finished","protocolVersion":1,"executionId":"id","started":false,"exitCode":null,"terminationReason":"engine_failure","errorCode":null,"cleanupComplete":true}`,
		`{"type":"finished","protocolVersion":1,"executionId":"id","started":true,"exitCode":0,"terminationReason":"natural_exit","errorCode":"output_incomplete","cleanupComplete":false}`,
		`{"type":"finished","protocolVersion":1,"executionId":"id","started":true,"exitCode":0,"terminationReason":"natural_exit","errorCode":"cleanup_incomplete","cleanupComplete":true}`,
	}
	for _, data := range bad {
		if _, err := ParseMessage([]byte(data)); err == nil {
			t.Fatal("accepted", data)
		}
	}
}

func TestMessageFrameBudgetIncludesDelimiter(t *testing.T) {
	data, _ := json.Marshal(NewMessage("heartbeat", "id"))
	atLimit := strings.Repeat(" ", MaxFrameBytes-1-len(data)) + string(data)
	if _, err := ParseMessage([]byte(atLimit)); err != nil {
		t.Fatal("rejected maximum valid frame", err)
	}
	if _, err := ParseMessage([]byte(" " + atLimit)); err == nil {
		t.Fatal("accepted frame over delimiter-inclusive budget")
	}
}
