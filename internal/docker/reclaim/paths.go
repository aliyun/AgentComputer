package reclaim

import (
	"encoding/json"
	"io/fs"
	"strconv"
	"strings"
)

const cgroupMount = "/sys/fs/cgroup"
const descriptorPrefix = "cgroup-descriptor:"

// Descriptors come only from procfs, never from request-supplied paths.
type controllerPath struct {
	Mount    string `json:"mount"`
	Relative string `json:"relative"`
	MountID  uint64 `json:"mount_id"`
	Device   string `json:"device"`
}

type groupPath struct {
	Version int            `json:"version"`
	Memory  controllerPath `json:"memory"`
	Freezer controllerPath `json:"freezer"`
}

func cgroupPath(membership, mountinfo []byte, id string) (string, error) {
	p, err := discoverGroup(membership, mountinfo, id)
	if err != nil || p.Version != 2 || p.Memory.Mount != cgroupMount {
		return "", fs.ErrInvalid
	}
	return p.Memory.Relative, nil
}

func discoverGroup(membership, mountinfo []byte, id string) (groupPath, error) {
	if !validID(id) {
		return groupPath{}, fs.ErrInvalid
	}
	members := make(map[string]string)
	for _, line := range strings.Split(string(membership), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, ":", 3)
		if len(f) != 3 || !cleanAbsolute(f[2]) {
			return groupPath{}, fs.ErrInvalid
		}
		if _, err := counter([]byte(f[0])); err != nil {
			return groupPath{}, fs.ErrInvalid
		}
		controllers := strings.Split(f[1], ",")
		if f[0] == "0" {
			if f[1] != "" {
				return groupPath{}, fs.ErrInvalid
			}
			controllers = []string{"unified"}
		} else if f[1] == "" {
			return groupPath{}, fs.ErrInvalid
		}
		for _, controller := range controllers {
			if controller == "" || members[controller] != "" {
				return groupPath{}, fs.ErrInvalid
			}
			members[controller] = f[2]
		}
	}
	// Hybrid hosts may expose 0:: without unified memory; explicit v1 wins.
	version, memory := 2, "unified"
	if members["memory"] != "" {
		version, memory = 1, "memory"
	}
	if members[memory] == "" || version == 1 && members["freezer"] == "" {
		return groupPath{}, fs.ErrInvalid
	}
	find := func(controller string) (controllerPath, error) {
		var found controllerPath
		for _, line := range strings.Split(string(mountinfo), "\n") {
			f := strings.Fields(line)
			if len(f) < 10 {
				continue
			}
			separator := -1
			for i := 6; i < len(f); i++ {
				if f[i] == "-" {
					separator = i
					break
				}
			}
			if separator < 0 || separator+3 >= len(f) {
				continue
			}
			if controller == "unified" {
				if f[separator+1] != "cgroup2" {
					continue
				}
			} else if f[separator+1] != "cgroup" || !hasCSVField(f[separator+3], controller) {
				continue
			}
			root, err := mountUnescape(f[3])
			if err != nil || !cleanAbsolute(root) {
				return controllerPath{}, fs.ErrInvalid
			}
			mount, err := mountUnescape(f[4])
			if err != nil || !cleanAbsolute(mount) || mount == "/" {
				return controllerPath{}, fs.ErrInvalid
			}
			prefix := root
			if prefix != "/" {
				prefix += "/"
			}
			if !strings.HasPrefix(members[controller], prefix) {
				continue
			}
			rel := strings.TrimPrefix(members[controller], prefix)
			if !validRelative(rel) || !idComponent(rel, id) {
				return controllerPath{}, fs.ErrInvalid
			}
			mountID, err := counter([]byte(f[0]))
			if err != nil || mountID == 0 || !validDevice(f[2]) || found.Mount != "" {
				return controllerPath{}, fs.ErrInvalid
			}
			found = controllerPath{Mount: mount, Relative: rel, MountID: mountID, Device: f[2]}
		}
		if found.Mount == "" {
			return controllerPath{}, fs.ErrInvalid
		}
		return found, nil
	}
	p := groupPath{Version: version}
	var err error
	p.Memory, err = find(memory)
	if err == nil && version == 1 {
		p.Freezer, err = find("freezer")
	}
	return p, err
}

func hasCSVField(s, field string) bool {
	for _, f := range strings.Split(s, ",") {
		if f == field {
			return true
		}
	}
	return false
}

func validRelative(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && cleanAbsolute("/"+p)
}

func validDevice(device string) bool {
	f := strings.Split(device, ":")
	if len(f) != 2 {
		return false
	}
	for _, s := range f {
		n, err := counter([]byte(s))
		if err != nil || strconv.FormatUint(n, 10) != s || n > 1<<32-1 {
			return false
		}
	}
	return true
}

func encodeGroupPath(p groupPath) (string, error) {
	b, err := json.Marshal(p)
	return descriptorPrefix + string(b), err
}

func decodeGroupPath(s string) (groupPath, error) {
	var p groupPath
	if !strings.HasPrefix(s, descriptorPrefix) || len(s) > readDescriptorLimit {
		return p, fs.ErrInvalid
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(s, descriptorPrefix)), &p); err != nil {
		return p, fs.ErrInvalid
	}
	valid := func(c controllerPath) bool {
		return cleanAbsolute(c.Mount) && c.Mount != "/" && validRelative(c.Relative) && c.MountID > 0 && validDevice(c.Device)
	}
	if (p.Version != 1 && p.Version != 2) || !valid(p.Memory) || p.Version == 1 && !valid(p.Freezer) || p.Version == 2 && p.Freezer != (controllerPath{}) {
		return groupPath{}, fs.ErrInvalid
	}
	return p, nil
}

const readDescriptorLimit = 64 << 10

func idComponent(p, id string) bool {
	for _, component := range strings.Split(p, "/") {
		if component == id || component == "docker-"+id+".scope" {
			return true
		}
	}
	return false
}

func mountUnescape(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+3 >= len(s) {
			return "", fs.ErrInvalid
		}
		switch s[i+1 : i+4] {
		case "040":
			b.WriteByte(' ')
		case "011":
			b.WriteByte('\t')
		case "012":
			b.WriteByte('\n')
		case "134":
			b.WriteByte('\\')
		default:
			return "", fs.ErrInvalid
		}
		i += 3
	}
	return b.String(), nil
}
