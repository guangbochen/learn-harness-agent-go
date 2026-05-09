package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SafePath resolves a relative path within the workspace directory.
// Returns an error if the resolved path escapes the workspace.
func SafePath(workDir, p string) (string, error) {
	absPath := filepath.Join(workDir, p)
	absPath, err := filepath.Abs(absPath)
	if err != nil {
		return "", err
	}
	workDirAbs, err := filepath.Abs(workDir)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(absPath, workDirAbs) {
		return "", fmt.Errorf("path escapes workspace: %s", p)
	}
	return absPath, nil
}

// IsDangerous checks if a shell command contains dangerous substrings.
func IsDangerous(command string) bool {
	dangerous := []string{"rm -rf /", "sudo ", "shutdown", "reboot", "> /dev/"}
	for _, d := range dangerous {
		if strings.Contains(command, d) {
			return true
		}
	}
	return false
}

// Truncate cuts a string to at most n runes.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// Getenv returns the value of the environment variable, or def if not set.
func Getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
