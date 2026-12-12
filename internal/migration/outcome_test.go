package migration_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ftarasenko/koc/internal/migration"
)

func TestPartialErrorSurvivesWrapping(t *testing.T) {
	err := fmt.Errorf("verify: %w", &migration.PartialError{Count: 2})
	if !errors.Is(err, migration.ErrPartial) {
		t.Fatal("partial result lost its exit classification")
	}
	var partial *migration.PartialError
	if !errors.As(err, &partial) || partial.Count != 2 {
		t.Fatalf("partial count lost: %v", err)
	}
	if partial.Error() != "2 object(s) differ or remain incomplete" {
		t.Fatalf("unexpected summary: %v", partial)
	}
}
