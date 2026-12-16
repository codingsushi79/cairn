package agent

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/llm"
)

// A resumed chat keeps its last-updated time, so saving it again doesn't
// reset the date shown in session lists.
func TestLoadFileKeepsUpdated(t *testing.T) {
	t.Setenv("CAIRN_DATA_DIR", t.TempDir())
	cfg := &config.Config{}
	reg := config.Detect(cfg)
	s := NewSession(t.TempDir(), cfg, reg)
	s.Messages = []llm.Message{{Role: llm.RoleUser, Text: "hi"}}
	s.Updated = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	other := NewSession(s.Cwd, cfg, reg)
	if err := other.LoadFile(filepath.Join(sessionsDir(), s.ID+".json")); err != nil {
		t.Fatal(err)
	}
	if !other.Updated.Equal(s.Updated) {
		t.Fatalf("Updated = %v, want %v", other.Updated, s.Updated)
	}
}
