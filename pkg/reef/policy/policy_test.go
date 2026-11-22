package policy

import "testing"

func TestDefaultIsAuto(t *testing.T) {
	p := Default()
	if p.Mode != ModeAuto {
		t.Fatalf("Default() mode = %q, want %q", p.Mode, ModeAuto)
	}
}

func TestValid(t *testing.T) {
	cases := []struct {
		mode Mode
		want bool
	}{
		{ModeAuto, true},
		{ModeSupervised, true},
		{Mode(""), false},
		{Mode("manual"), false},
	}
	for _, c := range cases {
		p := Policy{Mode: c.mode}
		if got := p.Valid(); got != c.want {
			t.Errorf("Policy{%q}.Valid() = %v, want %v", c.mode, got, c.want)
		}
	}
}

func TestAllowed(t *testing.T) {
	// auto policy allows everything (no human approval needed).
	auto := Default()
	if !auto.Allowed(ModeAuto) {
		t.Error("auto.Allowed(auto) = false, want true")
	}
	if !auto.Allowed(ModeSupervised) {
		t.Error("auto.Allowed(supervised) = false, want true")
	}

	// supervised policy blocks operations that require approval.
	sup := Policy{Mode: ModeSupervised}
	if sup.Allowed(ModeSupervised) {
		t.Error("supervised.Allowed(supervised) = true, want false (needs approval)")
	}
	if !sup.Allowed(ModeAuto) {
		t.Error("supervised.Allowed(auto) = false, want true (ordinary ops still run)")
	}
}
