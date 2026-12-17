// Package migration holds what the service migrations share.
package migration

import (
	"errors"
	"fmt"
)

// ErrPartial marks a migration that finished with required work left undone.
var ErrPartial = errors.New("migration incomplete")

// PartialError counts the objects a migration could not complete or that differ.
type PartialError struct{ Count int }

func (e *PartialError) Error() string {
	return fmt.Sprintf("%d object(s) differ or remain incomplete", e.Count)
}

// Unwrap lets errors.Is match ErrPartial.
func (e *PartialError) Unwrap() error { return ErrPartial }
