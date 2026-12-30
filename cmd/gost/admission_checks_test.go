package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-gost/x/registry"
	"github.com/stretchr/testify/require"
)

func TestAdmissionCheckProcess(t *testing.T) {
	if path := os.Getenv("GOST_TEST_ADMISSION_SENTINEL"); path != "" {
		if _, err := os.Stat(path); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func TestRegisterAdmissionChecks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "checks.json")
	sentinel := filepath.Join(dir, "online")
	t.Setenv("GOST_TEST_ADMISSION_SENTINEL", sentinel)
	executable, err := os.Executable()
	require.NoError(t, err)

	write := func(defs []admissionCheckDefinition) {
		t.Helper()
		data, err := json.Marshal(defs)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0600))
	}

	r := registry.AdmissionCheckRegistry()
	const name = "cli-local-check"
	t.Cleanup(func() { r.Unregister(name) })
	valid := admissionCheckDefinition{
		Name: name, Command: []string{executable, "-test.run=^TestAdmissionCheckProcess$"}, Timeout: "3s",
	}

	require.NoError(t, registerAdmissionChecks(""))
	require.False(t, r.IsRegistered(name))
	require.Error(t, registerAdmissionChecks(path))

	for _, tc := range []struct {
		name string
		bad  admissionCheckDefinition
	}{
		{"duplicate", valid},
		{"missing name", admissionCheckDefinition{Command: valid.Command, Timeout: "1s"}},
		{"missing command", admissionCheckDefinition{Name: "other", Timeout: "1s"}},
		{"relative executable", admissionCheckDefinition{Name: "other", Command: []string{"check"}, Timeout: "1s"}},
		{"invalid timeout", admissionCheckDefinition{Name: "other", Command: valid.Command, Timeout: "-1s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write([]admissionCheckDefinition{valid, tc.bad})
			require.Error(t, registerAdmissionChecks(path))
			require.False(t, r.IsRegistered(name), "invalid definitions must not register earlier checks")
		})
	}
	write([]admissionCheckDefinition{valid})
	require.NoError(t, registerAdmissionChecks(path))
	check := r.Get(name)
	require.NotNil(t, check)
	require.Error(t, check(t.Context()))

	// Editing the file does not change the registered executable or arguments.
	write([]admissionCheckDefinition{{Name: name, Command: []string{executable, "-test.run=invalid"}, Timeout: "1ns"}})
	require.NoError(t, os.WriteFile(sentinel, nil, 0600))
	require.NoError(t, check(t.Context()))
	require.Error(t, registerAdmissionChecks(path), "a registered name cannot be redefined")
}
