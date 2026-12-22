package gocq

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

func TestRemoveOldFiles(t *testing.T) {
	logs := test.NewGlobal()
	dir, target := t.TempDir(), filepath.Join(t.TempDir(), "target")
	old, young := filepath.Join(dir, "old"), filepath.Join(dir, "young")
	nested, link := filepath.Join(dir, "sub", "old"), filepath.Join(dir, "link")
	require.NoError(t, os.Mkdir(filepath.Dir(nested), 0o755))
	for file, age := range map[string]time.Duration{
		old:    cacheMaxAge + time.Minute,
		young:  cacheMaxAge - time.Minute,
		nested: 2 * cacheMaxAge,
		target: 2 * cacheMaxAge,
	} {
		require.NoError(t, os.WriteFile(file, nil, 0o644))
		mtime := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(file, mtime, mtime))
	}
	require.NoError(t, os.Symlink(target, link))

	removeOldFiles(dir, cacheMaxAge)
	require.NoFileExists(t, old)
	require.FileExists(t, young)

	// With no minimum age only the subfolder and the symlink are left.
	removeOldFiles(dir, 0)
	require.NoFileExists(t, young)
	require.FileExists(t, nested)
	require.FileExists(t, link)
	require.FileExists(t, target)

	removeOldFiles(filepath.Join(dir, "missing"), 0)
	require.Empty(t, logs.AllEntries())
}
