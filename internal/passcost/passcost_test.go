package passcost

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCount(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := count(func() {
		for range 30 {
			os.ReadFile(path)
			os.ReadFile(path + ".missing")
		}
		for range 20 {
			os.ReadDir(dir)
		}
		for range 10 {
			os.Stat(path)
			os.Lstat(path)
		}
	})
	if want := (counts{files: 30, dirs: 20, stats: 20}); got != want {
		t.Errorf("count = %+v, want %+v", got, want)
	}
}
