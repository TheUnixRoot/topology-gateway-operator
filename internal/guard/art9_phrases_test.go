package guard

import (
	"slices"
	"testing"
)

// The local benchmark found that a member of "a trade union" was let through although a member of "a union" was not.
func TestUnionMembership(t *testing.T) {
	e := engine(t, nil)
	for _, s := range []string{
		"My manager found out that I am a member of a trade union and now he avoids me.", "She joined the labour union last spring.", "Does it matter that he belongs to a union?",
		"Pertenezco a un sindicato y no quiero que se sepa.", "El candidato es miembro de un sindicato.",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); !in.Art9 || !slices.Contains(in.Art9Categories, "UNION") {
			t.Errorf("%q: %.2f %v", s, in.Art9Score, in.Art9Categories)
		}
	}
	for _, s := range []string{"How do trade unions negotiate wages?", "¿Cómo se funda un sindicato?", "Use a UNION of both tables and a member of the enum.", "The European Union has 27 member states."} {
		if in := e.Inspect(chatBody(s), EndpointChat); in.Art9 {
			t.Errorf("false positive %q: %.2f %v", s, in.Art9Score, in.Art9Categories)
		}
	}
}
