package security

import "testing"

func TestPasswordHashAndVerify(t *testing.T) {
	h, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(h, "correct horse battery staple") {
		t.Fatal("correct password did not verify")
	}
	if VerifyPassword(h, "wrong password") {
		t.Fatal("wrong password verified")
	}
}
func TestEncryptDecrypt(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	enc, err := Encrypt(key, "sensitive-value")
	if err != nil {
		t.Fatal(err)
	}
	dec, err := Decrypt(key, enc)
	if err != nil {
		t.Fatal(err)
	}
	if dec != "sensitive-value" {
		t.Fatalf("got %q", dec)
	}
	other := make([]byte, 32)
	if _, err = Decrypt(other, enc); err == nil {
		t.Fatal("decrypt should fail with the wrong key")
	}
}
