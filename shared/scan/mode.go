package scan

import (
	"context"
	"errors"
	"fmt"
)

// Storage modes of a library (libraries.source_mode).
const (
	// ModeVault libraries keep their originals as encrypted objects.
	ModeVault = "vault"
	// ModeNative libraries read their originals in place, as verified
	// source versions.
	ModeNative = "native"
)

// Stored is what a mode step made of one original, written by the
// classifier's Apply in the transaction that records the file. It is empty
// until the vault publish (MV-209) and the native source version (hybrid
// H4.3) fill it in.
type Stored struct{}

// ModeStep runs once per classified original, after the diff and before
// Apply, with the original's Source.
type ModeStep func(ctx context.Context, lib Library, o *Original, src Source) (Stored, error)

// modeSteps maps a storage mode to its step: each Service's default.
func modeSteps() map[string]ModeStep {
	return map[string]ModeStep{ModeVault: vaultStep, ModeNative: nativeStep}
}

// modeStep is the step of a library's storage mode; an unknown mode is an
// error, never a default.
func (s *Service) modeStep(mode string) (ModeStep, error) {
	if step, ok := s.steps[mode]; ok {
		return step, nil
	}
	return nil, fmt.Errorf("unknown library storage mode %q", mode)
}

// vaultStep does nothing beyond what the scan already does (probe and
// apply); the publish lands here.
func vaultStep(context.Context, Library, *Original, Source) (Stored, error) {
	return Stored{}, nil
}

// errNativeNotBuilt refuses a native library: none can be created until
// the native source version is built (hybrid H4.3).
var errNativeNotBuilt = errors.New("native libraries are not scanned yet")

func nativeStep(context.Context, Library, *Original, Source) (Stored, error) {
	return Stored{}, errNativeNotBuilt
}
