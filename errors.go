package apfs

import (
	"errors"
	"fmt"
)

var (
	// ErrUnsupported reports input that Reader does not read although it may
	// be valid: another container layout, volume feature or compression type,
	// or a structure past one of Reader's own limits. A caller can fall back
	// to another reader. Errors for damaged input do not wrap it.
	ErrUnsupported = errors.New("unsupported by the APFS reader")

	// ErrEncrypted reports encrypted metadata or file data. It wraps
	// ErrUnsupported.
	ErrEncrypted = fmt.Errorf("%w: encrypted data", ErrUnsupported)
)
