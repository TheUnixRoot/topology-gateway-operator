package guard

import "testing"

// Developers use these words without talking about anybody. What a tool prints stays in the history of an agent, so one false
// positive there ends the conversation.
func TestWordsOfDevelopersAreNoArt9(t *testing.T) {
	e := engine(t, nil)
	commit := func(author, subject string) string {
		return "commit 1a2b3c4\nAuthor: " + author + " <dev@example.com>\n\n    " + subject + "\n"
	}
	for _, s := range []string{
		// new in cc8cd7a
		"The discriminant field belongs to the union, not to the struct.", "Check whether the value belongs to a union in C.", "Which members of a union share memory in C?",
		// older phrases that count without any context
		"Is string a member of the union type?", "Tom joined the union type with an intersection in TypeScript.", "warning: converting to 'int' from 'double'", "Converting to JSON fails with an error.",
		"The result came out as NaN.", "The timestamps come out as null.", "My transition does not work in Safari.", "Each follower votes for one candidate leader.", "Javier está de baja en la lista de correo.",
		// terms next to "I have" or to the address of an author
		"I have a framework-agnostic component.", "I have non-binary files in the repository.", "I have an IVF index in FAISS.", "I have the SHA-256 fingerprint of the certificate.", "Tengo una estimación conservadora del coste.",
		commit("Bob", "Make the cache layer framework-agnostic"), commit("Bob", "Skip non-binary files"), commit("Bob", "Compare the fingerprint of the certificate"), commit("Christian", "Fix typo"),
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); in.Art9 {
			t.Errorf("%q: %.2f %v", s, in.Art9Score, in.Art9Categories)
		}
	}
	for _, s := range []string{
		"I am converting to Islam.", "She came out as lesbian last year.", "Marta es mi hermana y esta de baja por ansiedad.", "He joined the union last spring.", "Does it matter that he belongs to a union?",
		"I am agnostic.", "My sister is non-binary.", "My wife started IVF in May.", "They stored my fingerprint without asking.", "My husband is Christian and we go to church.",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); !in.Art9 {
			t.Errorf("missed %q: %.2f", s, in.Art9Score)
		}
	}
}

// Only the technical use of a word is let through: the same words stay blocked where they are about somebody.
func TestTechnicalUseOfATermIsNarrow(t *testing.T) {
	e := engine(t, nil)
	for _, s := range []string{
		"The field is a member of the union.", "The core is agnostic to the storage backend, ask dev@example.com.", "The library is framework\u2011agnostic, ask dev@example.com.",
		"if l.Fingerprint != fingerprint(cert) { // dev@example.com", "SHA-256 fingerprint of the host key, dev@example.com", "My father's node votes for itself.",
		"From: \"Weber, Christian\" <cw@example.com>", "To: Bob <bob@example.com>, Christian <c@example.com>", "Author: Christian Weber <christian.weber@example.com>", "Author: J. S. Parkinson <[PII:EMAIL_1]>",
		`Christian Weber \u003ccw@example.com\u003e`,
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); in.Art9 {
			t.Errorf("false positive %q: %.2f %v", s, in.Art9Score, in.Art9Categories)
		}
	}
	for _, s := range []string{
		"My sister is a non-binary data scientist.", "My sister is non-binary and maintains the files.", "Name: Ana\nEmail: ana@example.com\nReligion: agnostic\nLanguage: English", `{"email":"ana@example.com","gender":"non-binary","files":3}`,
		"The fingerprint of ana@example.com is stored.", "Employee ana@example.com, fingerprint: enrolled.", "I am a believer.", "She is conservadora.", "The new nurse joined the union.", "Everyone here belongs to the union of key workers.",
		"My father votes for the Republican party.", "She votes for Labour every time.", "I am converting to my husband's religion.", "My transition started two years ago.", "My parents accepted my transition.",
		"Religion: Christian. Ana Weber <ana@example.com>", "Religion: Christian <ana@example.com>", "Christian Weber <cw@example.com> is agnostic.", "Ana Gay <ana@example.com> has HIV.", "Marta está de baja en la empresa.",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); !in.Art9 {
			t.Errorf("missed %q: %.2f", s, in.Art9Score)
		}
	}
}
