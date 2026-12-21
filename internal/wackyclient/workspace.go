// Package wackyclient is a gRPC AgentService client of a wackypub stdio-serve child
// process. It does not import wackypub's SDK: only the generated protocol client
// package and the small stdio-pipe helper, so this binary stays a protocol client,
// never an embed.
package wackyclient

import (
	"fmt"
	"os"
	"path/filepath"
)

// RootMarkerFile names the file that marks a directory as a wackypub workspace root.
// Duplicated here rather than imported, so this package depends on nothing beyond the
// generated AgentService client it actually talks to.
const RootMarkerFile = "WACKYPUB_ROOT"

// ResolveWorkspaceDir mirrors the wackypub CLI's own resolution: an explicit directory
// must contain the marker file, otherwise the marker is searched from the current
// directory upward. The resolved path is handed to the spawned stdio-serve child as its
// working directory and is what the client sends as workspace_dir on every request.
func ResolveWorkspaceDir(dir string, explicit bool) (string, error) {
	if explicit {
		clean := filepath.Clean(dir)
		if !fileExists(filepath.Join(clean, RootMarkerFile)) {
			return "", fmt.Errorf("workspace directory %q does not contain a %s marker file", dir, RootMarkerFile)
		}
		return clean, nil
	}

	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getting current directory: %w", err)
	}
	for d := cwd; ; {
		if fileExists(filepath.Join(d, RootMarkerFile)) {
			return d, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", fmt.Errorf("no %s marker file found in %q or any parent directory", RootMarkerFile, cwd)
		}
		d = parent
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
