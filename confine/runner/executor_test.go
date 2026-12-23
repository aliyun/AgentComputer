package runner

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/aliyun/AgentComputer/confine/model"
	"github.com/aliyun/AgentComputer/confine/workdir"
)

func TestStreamObserverObserve(t *testing.T) {
	t.Run("without capture head only counts length", func(t *testing.T) {
		o := streamObserver{captureHead: false}
		o.observe([]byte("hello world"))
		assert.Equal(t, 11, o.length)
		assert.Nil(t, o.head)
	})

	t.Run("with capture head stores leading bytes", func(t *testing.T) {
		o := streamObserver{captureHead: true}
		o.observe([]byte("hello"))
		assert.Equal(t, 5, o.length)
		assert.Equal(t, "hello", string(o.head))
	})

	t.Run("capture head truncates at stderrProbeLen", func(t *testing.T) {
		o := streamObserver{captureHead: true}
		// Feed a chunk larger than stderrProbeLen
		large := make([]byte, stderrProbeLen+50)
		for i := range large {
			large[i] = 'x'
		}
		o.observe(large)
		assert.Equal(t, stderrProbeLen+50, o.length)
		assert.Equal(t, stderrProbeLen, len(o.head))
	})

	t.Run("multiple small chunks accumulate head up to probe len", func(t *testing.T) {
		o := streamObserver{captureHead: true}
		o.observe([]byte("aaa"))
		o.observe([]byte("bbb"))
		assert.Equal(t, 6, o.length)
		assert.Equal(t, "aaabbb", string(o.head))
	})

	t.Run("empty chunk does not modify state", func(t *testing.T) {
		o := streamObserver{captureHead: true}
		o.observe([]byte{})
		assert.Equal(t, 0, o.length)
		assert.Empty(t, o.head)
	})
}

func TestStreamObserverHasBwrapPrefix(t *testing.T) {
	cases := []struct {
		name string
		head []byte
		want bool
	}{
		{"exact bwrap prefix", []byte("bwrap: error"), true},
		{"leading whitespace then bwrap", []byte("  bwrap: error"), true},
		{"tab before bwrap", []byte("\tbwrap: error"), true},
		{"no bwrap prefix", []byte("some other error"), false},
		{"empty head", []byte{}, false},
		{"nil head", nil, false},
		{"partial prefix", []byte("bwrap"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := streamObserver{head: tc.head}
			assert.Equal(t, tc.want, o.hasBwrapPrefix())
		})
	}
}

func TestNewExecutor(t *testing.T) {
	cfg := model.IsolationConfig{Networks: "unshare"}
	e := NewExecutor("/opt/bwrap", cfg, nil, nil, nil)
	assert.Equal(t, "/opt/bwrap", e.bwrapPath)
	assert.Equal(t, "unshare", e.isolation.Networks)
	assert.Nil(t, e.workDir)
	assert.Equal(t, 0, e.seccompChildFd)
}

func TestHostScriptPath(t *testing.T) {
	wd, cleanup := prepareTempWorkDir(t)
	defer cleanup()

	e := NewExecutor("/opt/bwrap", model.IsolationConfig{}, wd, nil, nil)
	assert.Equal(t, wd.HostPath()+"/"+scriptFileName, e.HostScriptPath())
}

func TestIsolationScriptPath(t *testing.T) {
	t.Run("temporary workdir maps to /workspace", func(t *testing.T) {
		wd, cleanup := prepareTempWorkDir(t)
		defer cleanup()

		e := NewExecutor("/opt/bwrap", model.IsolationConfig{}, wd, nil, nil)
		assert.Equal(t, "/workspace/script.sh", e.IsolationScriptPath())
	})

	t.Run("specified workdir uses original path", func(t *testing.T) {
		wd, taskErr := workdir.Prepare("test-specified", "/opt/job")
		if taskErr != nil {
			t.Fatalf("Prepare failed: %v", taskErr)
		}

		e := NewExecutor("/opt/bwrap", model.IsolationConfig{}, wd, nil, nil)
		assert.Equal(t, "/opt/job/script.sh", e.IsolationScriptPath())
	})
}
