//go:build !linux

package harness

import "errors"

// suspendProcess is a no-op outside Linux containers.
func suspendProcess(_ int) error { return errors.New("suspend requires linux") }

func resumeProcess(_ int) error { return errors.New("resume requires linux") }
