package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/eval"
	"gopkg.in/yaml.v3"
)

func TestEvalExport_ProducesLoadableRedactedSuite(t *testing.T) {
	app := newServeTestApp(t)
	sid := seedDemoTrajectory(app)

	suite, err := buildExportedEvalSuite(app, "demo-suite", []string{sid})
	if err != nil {
		t.Fatalf("buildExportedEvalSuite: %v", err)
	}
	raw, err := yaml.Marshal(suite)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	outPath := filepath.Join(t.TempDir(), "exported.yaml")
	if err := os.WriteFile(outPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, err := eval.LoadSuite(outPath)
	if err != nil {
		t.Fatalf("eval.LoadSuite rejected exported YAML: %v\nYAML:\n%s", err, string(raw))
	}
	if len(loaded.Cases) != 1 || !strings.Contains(loaded.Cases[0].Assert.Gate, "go test") {
		t.Fatalf("unexpected exported case: %+v", loaded.Cases)
	}
}
