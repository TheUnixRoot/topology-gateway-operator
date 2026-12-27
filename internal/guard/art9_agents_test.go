package guard

import "testing"

// Older models get the reminders of Claude Code in the message of the user: the text of its skill "dataviz" and its attribution
// line, whose address counts as an identity. Agents also read git logs, where the names of authors are not beliefs or diseases.
func TestTextOfAgentsIsNoArt9(t *testing.T) {
	e := engine(t, nil)
	for _, s := range []string{
		"Teaches a design-system-agnostic method: a form heuristic.\nCo-Authored-By: Claude Haiku 4.5 <noreply@anthropic.com>\nhola",
		"The library is framework-agnostic. Contact: ana@example.org",
		"commit 1a2b3c\nAuthor: Christian Weber <cw@example.org>\n\n    fix the build",
		"commit 1a2b3c\nAuthor: Simon Parkinson <sp@example.org>\n\n    fix the build",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); in.Art9 {
			t.Errorf("false positive %q: %.2f %v", s, in.Art9Score, in.Art9Categories)
		}
	}
	for _, s := range []string{ // what a fix must not give up
		"I am Christian and I pray daily.", "My colleague is agnostic.", "ana@example.org is Christian.", "Employee ana@example.org, religion: agnostic.",
		"Ana Weber <ana@example.org> is Christian.", "My patient is Christian <ana@example.org>.", "Ana Weber <ana@example.org> has Parkinson.", "12345678Z, Parkinson",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); !in.Art9 {
			t.Errorf("missed %q: %.2f", s, in.Art9Score)
		}
	}
}
