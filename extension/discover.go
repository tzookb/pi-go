package extension

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// interpreters maps file extensions to the command that runs them.
var interpreters = map[string][]string{
	".py":  {"python3"},
	".js":  {"node"},
	".mjs": {"node"},
	".ts":  {"npx", "--yes", "tsx"},
	".rb":  {"ruby"},
	".sh":  {"sh"},
}

// Manifest is the optional extension.json in an extension directory.
type Manifest struct {
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

// SpecForPath turns a file or directory into a ProcessSpec:
//
//   - file with a known extension (.py .js .mjs .ts .rb .sh): run with its interpreter
//   - executable file: run directly
//   - directory: extension.json manifest, else index.{py,js,mjs,ts} or an executable "extension"
func SpecForPath(path string) (ProcessSpec, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return ProcessSpec{}, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return ProcessSpec{}, err
	}
	name := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
	if !st.IsDir() {
		if interp, ok := interpreters[strings.ToLower(filepath.Ext(abs))]; ok {
			return ProcessSpec{Name: name, Command: interp[0], Args: append(append([]string{}, interp[1:]...), abs), Origin: abs}, nil
		}
		if st.Mode()&0o111 != 0 {
			return ProcessSpec{Name: name, Command: abs, Origin: abs}, nil
		}
		return ProcessSpec{}, fmt.Errorf("%s: not executable and no known interpreter for %q", abs, filepath.Ext(abs))
	}
	if b, err := os.ReadFile(filepath.Join(abs, "extension.json")); err == nil {
		var m Manifest
		if err := json.Unmarshal(b, &m); err != nil {
			return ProcessSpec{}, fmt.Errorf("%s/extension.json: %w", abs, err)
		}
		if m.Command == "" {
			return ProcessSpec{}, fmt.Errorf("%s/extension.json: command is required", abs)
		}
		if m.Name == "" {
			m.Name = filepath.Base(abs)
		}
		return ProcessSpec{Name: m.Name, Command: m.Command, Args: m.Args, Env: m.Env, Dir: abs, Origin: abs}, nil
	}
	for _, entry := range []string{"index.py", "index.js", "index.mjs", "index.ts", "extension"} {
		p := filepath.Join(abs, entry)
		if _, err := os.Stat(p); err == nil {
			s, err := SpecForPath(p)
			if err != nil {
				return s, err
			}
			s.Name, s.Dir, s.Origin = filepath.Base(abs), abs, abs
			return s, nil
		}
	}
	return ProcessSpec{}, fmt.Errorf("%s: no extension.json, index file or executable \"extension\"", abs)
}

// Discover lists extensions one level deep in dir. Missing dirs yield nothing. Hidden entries,
// docs and entries ending in .disabled are skipped.
func Discover(dir string) ([]ProcessSpec, []error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []error{err}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var specs []ProcessSpec
	var errs []error
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") || strings.HasSuffix(n, ".disabled") ||
			strings.HasSuffix(n, ".md") || strings.HasSuffix(n, ".json") || strings.HasSuffix(n, ".txt") {
			continue
		}
		s, err := SpecForPath(filepath.Join(dir, n))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		specs = append(specs, s)
	}
	return specs, errs
}
