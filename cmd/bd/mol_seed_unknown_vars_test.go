package main

import "testing"

func TestVerifyFormulaRejectsUnknownVars(t *testing.T) {
	writeSearchableFormula(t, "unknown-vars-arm", unknownVarsArmFormula)

	for _, vars := range []map[string]string{
		{},
		{"worker": "bob"},
		{"fast": "true"},
		{"worker": "bob", "fast": "true"},
	} {
		if err := verifyFormula("unknown-vars-arm", vars); err != nil {
			t.Errorf("verifyFormula(%v) = %v, want nil", vars, err)
		}
	}

	err := verifyFormula("unknown-vars-arm", map[string]string{"wroker": "bob"})
	if err == nil {
		t.Fatal("verifyFormula accepted a --var no step can consume")
	}
	if want := "unknown variables: wroker (available: fast, worker)"; err.Error() != want {
		t.Fatalf("verifyFormula error = %q, want %q", err, want)
	}
}
