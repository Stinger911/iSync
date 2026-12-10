package hashcash

import (
	"strings"
	"testing"
)

func TestSolveValidate(t *testing.T) {
	token := Solve(10, "3685ad9d9ad9927e5fe48e711bb6101f")
	if !strings.HasPrefix(token, "1:10:3685ad9d9ad9927e5fe48e711bb6101f::") {
		t.Fatalf("unexpected token prefix: %s", token)
	}
	if !Validate(token) {
		t.Fatalf("token did not validate: %s", token)
	}
}

func TestSolveZeroBits(t *testing.T) {
	token := Solve(0, "abc")
	if token != "1:10:abc::0" {
		t.Fatalf("unexpected zero-bits token: %s", token)
	}
}

func TestSolveForHeader(t *testing.T) {
	token, err := SolveForHeader("10", "3685ad9d9ad9927e5fe48e711bb6101f")
	if err != nil {
		t.Fatal(err)
	}
	if !Validate(token) {
		t.Fatalf("token did not validate: %s", token)
	}
}

func TestParseResponse(t *testing.T) {
	info, err := ParseResponse("10", "3685ad9d9ad9927e5fe48e711bb6101f")
	if err != nil {
		t.Fatal(err)
	}
	if info.Bits != 10 || info.Challenge != "3685ad9d9ad9927e5fe48e711bb6101f" {
		t.Fatalf("unexpected info: %+v", info)
	}
}
