package utils

import (
	"testing"
)

func TestRandAlphaNumber(t *testing.T) {
	t.Logf("%s", RandAlphaNumber(12))
}

func TestGenerateBaseName(t *testing.T) {
	for i := 0; i < 3; i++ {
		name, _ := GenerateBaseName()
		t.Logf("%s", name)
	}
}
