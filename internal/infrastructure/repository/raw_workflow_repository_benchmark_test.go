package repository

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/awf-project/cli/internal/domain/schema"
)

func BenchmarkRawWorkflowCompareAndSaveDurability(b *testing.B) {
	repository := NewRawYAMLWorkflowRepository()
	path := filepath.Join(b.TempDir(), "workflow.yaml")
	first := []byte("name: first\n")
	second := []byte("name: second\n")
	if err := os.WriteFile(path, first, 0o600); err != nil {
		b.Fatal(err)
	}
	raw, err := repository.OpenRawWorkflow(context.Background(), path)
	if err != nil {
		b.Fatal(err)
	}
	revision := raw.Revision

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		draft := second
		if i%2 == 1 {
			draft = first
		}
		revision, err = repository.CompareAndSave(context.Background(), path, revision, draft)
		if err != nil {
			b.Fatal(err)
		}
		if revision != schema.NewRevision(draft) {
			b.Fatalf("saved revision = %q, want %q", revision, schema.NewRevision(draft))
		}
	}
}
