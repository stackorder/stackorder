package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type fakeTFConfig struct {
	Log           string          `json:"log"`
	Tofu          bool            `json:"tofu"`
	Version       string          `json:"version"`
	InitExit      int             `json:"init_exit"`
	LockFile      string          `json:"lock_file,omitempty"`
	InitLockCopy  string          `json:"init_lock_copy,omitempty"`
	ApplyNeeds    string          `json:"apply_needs,omitempty"`
	Backend       json.RawMessage `json:"backend,omitempty"`
	BackendType   string          `json:"backend_type,omitempty"`
	BackendBlock  []string        `json:"backend_block,omitempty"`
	WorkspaceExit int             `json:"workspace_exit"`
	PlanExit      int             `json:"plan_exit"`
	PlanOutput    string          `json:"plan_output"`
	ShowJSON      string          `json:"show_json"`
	NewPlanJSON   string          `json:"new_plan_json,omitempty"`
	ShowText      string          `json:"show_text"`
	ShowExit      int             `json:"show_exit"`
	StateJSON     string          `json:"state_json,omitempty"`
	StateExit     int             `json:"state_exit"`
	ApplyExit     int             `json:"apply_exit"`
	ApplyOutput   string          `json:"apply_output"`
	FailOutput    string          `json:"fail_output"`
}

func main() {
	os.Exit(run(os.Getenv("STACKORDER_TEST_FAKE_TF"), os.Args[1:]))
}

func run(cfgPath string, args []string) int {
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake terraform:", err)
		return 97
	}
	var cfg fakeTFConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		fmt.Fprintln(os.Stderr, "fake terraform:", err)
		return 97
	}
	if cfg.Log != "" {
		var line strings.Builder
		for _, a := range args {
			line.WriteString(a + "\x1f")
		}
		line.WriteString("\x1e")
		env := os.Environ()
		slices.Sort(env)
		for _, kv := range env {
			if (strings.HasPrefix(kv, "TF_VAR_") || strings.HasPrefix(kv, "STACKORDER_")) && !strings.HasPrefix(kv, "STACKORDER_TEST_FAKE_TF=") {
				line.WriteString(kv + "\x1f")
			}
		}
		f, err := os.OpenFile(cfg.Log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(line.String() + "\n")
			_ = f.Close()
		}
	}
	if len(args) == 0 {
		return 1
	}
	fail := func(code int) int {
		fmt.Fprintf(os.Stderr, "\nError: %s\n", cfg.FailOutput)
		return code
	}
	dataDir := cmp.Or(os.Getenv("TF_DATA_DIR"), ".terraform")
	lastFile := func() (string, bool) {
		f := args[len(args)-1]
		_, err := os.Stat(f)
		return f, err == nil
	}
	switch args[0] {
	case "version":
		if cfg.Tofu {
			fmt.Printf(`{"terraform_version":%q,"platform":"linux_amd64","provider_selections":{}}`+"\n", cfg.Version)
		} else {
			fmt.Printf(`{"terraform_version":%q,"platform":"linux_amd64","provider_selections":{},"terraform_outdated":false}`+"\n", cfg.Version)
		}
	case "init":
		fmt.Println("Terraform has been successfully initialized!")
		if cfg.InitExit != 0 {
			return fail(cfg.InitExit)
		}
		if cfg.InitLockCopy != "" {
			if data, err := os.ReadFile(".terraform.lock.hcl"); err == nil {
				_ = os.WriteFile(cfg.InitLockCopy, data, 0o600)
			}
		}
		if cfg.LockFile != "" {
			if data, err := os.ReadFile(cfg.LockFile); err == nil {
				_ = os.WriteFile(".terraform.lock.hcl", data, 0o600)
			}
		}
		switch {
		case cfg.BackendType != "":
			_ = os.MkdirAll(dataDir, 0o750)
			_ = os.WriteFile(filepath.Join(dataDir, "terraform.tfstate"), initBackend(cfg, args), 0o600)
		case len(cfg.Backend) > 0:
			_ = os.MkdirAll(dataDir, 0o750)
			_ = os.WriteFile(filepath.Join(dataDir, "terraform.tfstate"), cfg.Backend, 0o600)
		}
	case "workspace":
		if cfg.WorkspaceExit != 0 {
			return fail(cfg.WorkspaceExit)
		}
		_ = os.MkdirAll(dataDir, 0o750)
		_ = os.WriteFile(filepath.Join(dataDir, "environment"), []byte(args[len(args)-1]), 0o600)
		fmt.Printf("Switched to workspace %q.\n", args[len(args)-1])
	case "plan":
		fmt.Print(cfg.PlanOutput)
		if cfg.PlanExit == 1 {
			return fail(1)
		}
		for _, a := range args {
			if out, ok := strings.CutPrefix(a, "-out="); ok {
				_ = os.WriteFile(out, []byte("fake plan"), 0o600)
			}
		}
		return cfg.PlanExit
	case "show":
		if last := args[len(args)-1]; last == "show" || strings.HasPrefix(last, "-") {
			return showState(cfg, fail)
		}
		f, ok := lastFile()
		if !ok {
			fmt.Fprintf(os.Stderr, "Error: Failed to read the given file %s as a state or plan file\n", f)
			return 1
		}
		if cfg.ShowExit != 0 {
			return fail(cfg.ShowExit)
		}
		src := cfg.ShowText
		if slices.Contains(args, "-json") {
			src = cfg.ShowJSON
			if content, _ := os.ReadFile(f); cfg.NewPlanJSON != "" && string(content) == "fake plan" {
				src = cfg.NewPlanJSON
			}
		}
		out, err := os.ReadFile(src)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fake terraform:", err)
			return 97
		}
		_, _ = os.Stdout.Write(out)
	case "apply":
		f, ok := lastFile()
		if !ok {
			fmt.Fprintf(os.Stderr, "Error: Failed to load %q as a plan file\n", f)
			return 1
		}
		if info, err := os.Stat(cfg.ApplyNeeds); cfg.ApplyNeeds != "" && (err != nil || !info.Mode().IsRegular()) {
			fmt.Fprintf(os.Stderr, "Error: unable to load %s: no such file or directory\n", cfg.ApplyNeeds)
			return 1
		}
		fmt.Print(cfg.ApplyOutput)
		if cfg.ApplyExit != 0 {
			return fail(cfg.ApplyExit)
		}
		fmt.Println("Apply complete! Resources: 1 added, 0 changed, 0 destroyed.")
	case "output":
		fmt.Println("{}")
	}
	return 0
}

func showState(cfg fakeTFConfig, fail func(int) int) int {
	out := []byte(`{"format_version":"1.0"}`)
	if cfg.StateJSON != "" {
		var err error
		if out, err = os.ReadFile(cfg.StateJSON); err != nil {
			fmt.Fprintln(os.Stderr, "fake terraform:", err)
			return 97
		}
	}
	_, _ = os.Stdout.Write(out)
	if cfg.StateExit != 0 {
		return fail(cfg.StateExit)
	}
	return 0
}

func initBackend(cfg fakeTFConfig, args []string) []byte {
	lines := slices.Clone(cfg.BackendBlock)
	for _, a := range args {
		v, ok := strings.CutPrefix(a, "-backend-config=")
		switch {
		case !ok:
		case strings.Contains(v, "="):
			lines = append(lines, v)
		default:
			data, _ := os.ReadFile(v)
			lines = append(lines, strings.Split(string(data), "\n")...)
		}
	}
	settings := map[string]string{}
	for _, line := range lines {
		k, v, ok := strings.Cut(line, "=")
		if k = strings.TrimSpace(k); ok && k != "" {
			settings[k] = strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	out, _ := json.Marshal(map[string]any{"version": 3, "backend": map[string]any{"type": cfg.BackendType, "config": settings}})
	return out
}
