package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-gost/x/admission"
	"github.com/go-gost/x/registry"
)

type admissionCheckDefinition struct {
	Name    string   `json:"name"`
	Command []string `json:"command"`
	Timeout string   `json:"timeout"`
}

// registerAdmissionChecks loads the operator's local definitions at startup.
// The regular config parser and API cannot read or change these definitions.
func registerAdmissionChecks(filename string) error {
	if filename == "" {
		return nil
	}

	data, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("admission checks: %w", err)
	}
	var definitions []admissionCheckDefinition
	if err := json.Unmarshal(data, &definitions); err != nil {
		return fmt.Errorf("admission checks: %w", err)
	}

	r := registry.AdmissionCheckRegistry()
	checks := make(map[string]admission.Check, len(definitions))
	for _, d := range definitions {
		name := strings.TrimSpace(d.Name)
		if name == "" {
			return fmt.Errorf("admission check: name is required")
		}
		if _, ok := checks[name]; ok || r.IsRegistered(name) {
			return fmt.Errorf("duplicate admission check %q", name)
		}
		if len(d.Command) == 0 || !filepath.IsAbs(d.Command[0]) {
			return fmt.Errorf("admission check %q: command must begin with an absolute executable path", name)
		}
		timeout, err := time.ParseDuration(d.Timeout)
		if err != nil || timeout <= 0 {
			return fmt.Errorf("admission check %q: timeout must be a positive duration", name)
		}
		checks[name] = admission.CommandCheck(timeout, d.Command[0], d.Command[1:]...)
	}
	for name, check := range checks {
		if err := r.Register(name, check); err != nil {
			return fmt.Errorf("admission check %q: %w", name, err)
		}
	}
	return nil
}
