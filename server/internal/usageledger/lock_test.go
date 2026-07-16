package usageledger

import (
	"errors"
	"testing"
)

func TestAcquireRootLockIsExclusive(t *testing.T) {
	root := t.TempDir() + "/usage"
	first, err := AcquireRootLock(root)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	if _, err := AcquireRootLock(root); !errors.Is(err, ErrRootLocked) {
		t.Fatalf("second lock error=%v, want ErrRootLocked", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := AcquireRootLock(root)
	if err != nil {
		t.Fatalf("reacquire released lock: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}
