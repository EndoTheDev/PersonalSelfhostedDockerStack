package proxy

import "testing"

// Disabled keys are skipped by Acquire; an all-disabled pool errors instead of
// returning a key.
func TestAcquireSkipsDisabled(t *testing.T) {
	pool := newKeyPool([]KeyRow{
		{ID: 1, Plaintext: "k1", Disabled: true},
		{ID: 2, Plaintext: "k2"},
	}, nil)
	for i := 0; i < 3; i++ {
		key, _, err := pool.Acquire()
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if key != "k2" {
			t.Fatalf("acquire %d: got %q, want k2 (k1 is disabled)", i, key)
		}
	}

	allDisabled := newKeyPool([]KeyRow{{ID: 1, Plaintext: "k1", Disabled: true}}, nil)
	if _, _, err := allDisabled.Acquire(); err == nil {
		t.Fatal("all keys disabled: expected error, got a key")
	}
}