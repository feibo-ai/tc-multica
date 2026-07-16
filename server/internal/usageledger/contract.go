package usageledger

import (
	"fmt"

	"github.com/google/uuid"
)

// validateWireUUID and validateWireHash mirror the canonical server column
// contracts. Rejecting malformed producer data before it enters the durable
// outbox prevents a deterministic schema 4xx from becoming a retry loop.
func validateWireUUID(field, value string) error {
	if _, err := uuid.Parse(value); err != nil {
		return fmt.Errorf("invalid %s: %w", field, err)
	}
	return nil
}

func validateWireHash(field, value string) error {
	if len(value) != 64 {
		return fmt.Errorf("invalid %s: must be 64 lowercase hexadecimal characters", field)
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return fmt.Errorf("invalid %s: must be 64 lowercase hexadecimal characters", field)
		}
	}
	return nil
}
