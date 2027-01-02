package limit

import "testing"

// Anyone can name an account in a reset request, so that must not use up what
// the person may send to themselves.
func TestOwnEmailIsCountedApart(t *testing.T) {
	l, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if named, own := l.Email("id", "source")[0].Key(), l.OwnEmail("id", "source")[0].Key(); named == own {
		t.Fatalf("one counter for both: %v", own)
	}
}
