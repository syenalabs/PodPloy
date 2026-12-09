package edge

import "testing"

func TestValidDomain(t *testing.T) {
	valid := []string{"", "localhost", "example.com", "api.example.com", "a-b.example-2.org", "xn--bcher-kva.example"}
	for _, value := range valid {
		if !ValidDomain(value) {
			t.Errorf("expected %q to be valid", value)
		}
	}
	invalid := []string{".example.com", "example..com", "-bad.example", "bad-.example", "bad_label.example", "example.com.", "example.com/path", "https://example.com", "a" + string(make([]byte, 64)) + ".com"}
	for _, value := range invalid {
		if ValidDomain(value) {
			t.Errorf("expected %q to be invalid", value)
		}
	}
}
