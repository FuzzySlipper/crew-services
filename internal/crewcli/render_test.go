package crewcli

import (
	"strings"
	"testing"
)

func TestRenderMessageNamesSenderAndEndsWithReplyCommand(t *testing.T) {
	got := RenderMessage("s/abc", "m1", "  gate failed \n", "crew-codex", &SessionInfo{Runtime: "codex", Cwd: "/home/agent/dev/rusty-engine"})
	if !strings.HasPrefix(got, "Crew message m1 from s/abc, a Codex session in rusty-engine:\n\ngate failed\n\n") {
		t.Fatalf("unexpected header/body: %q", got)
	}
	if !strings.Contains(got, "not your user") || !strings.Contains(got, "memory") {
		t.Fatalf("missing the not-your-user notice: %q", got)
	}
	if !strings.HasSuffix(got, `Reply: crew-codex send --to s/abc "..."`) {
		t.Fatalf("missing reply line: %q", got)
	}
}

func TestRenderMessageWithUnknownSender(t *testing.T) {
	got := RenderMessage("crew-review", "m2", "check failed", "crew-claude", nil)
	if !strings.HasPrefix(got, "Crew message m2 from crew-review:") {
		t.Fatalf("unexpected header: %q", got)
	}
}

func TestRenderMessageFromServiceOriginHasNoReplyLine(t *testing.T) {
	got := RenderMessage("system/crew-review", "m3", "gate failed", "crew-claude", nil)
	if strings.Contains(got, "Reply:") {
		t.Fatalf("service notice offers a reply: %q", got)
	}
}

func TestRenderMailToASeatOffersAReplyAsTheSeat(t *testing.T) {
	got := RenderMail(Mail{Sender: "s/abc", MessageID: "m4", Body: "review this", Recipient: "crew.reviewer"}, "crew-claude", nil)
	if !strings.HasPrefix(got, "Crew message m4 to your seat crew.reviewer from s/abc:") {
		t.Fatalf("unexpected header: %q", got)
	}
	if !strings.HasSuffix(got, `Reply: crew-claude send --as crew.reviewer --to s/abc "..."`) {
		t.Fatalf("missing seat reply line: %q", got)
	}
}

func TestRenderMailFromASeatNamesOnlyTheSeat(t *testing.T) {
	got := RenderMail(Mail{Sender: "crew.lead", SenderSession: "s/xyz", MessageID: "m5", Body: "ship it"}, "crew-codex", &SessionInfo{Runtime: "claude-code", Cwd: "/w"})
	if !strings.HasPrefix(got, "Crew message m5 from crew.lead:") || !strings.HasSuffix(got, `crew-codex send --to crew.lead "..."`) {
		t.Fatalf("unexpected text: %q", got)
	}
}

func TestSeatNoticeHasNoReplyLine(t *testing.T) {
	if got := RenderMail(Mail{Sender: "fabric/seats", MessageID: "m6", Body: "You no longer hold the seat"}, "crew-claude", nil); strings.Contains(got, "Reply:") {
		t.Fatalf("seat notice offers a reply: %q", got)
	}
}

func TestResolveTakesASeatAddressAsIs(t *testing.T) {
	if got, err := Resolve("crew.reviewer", nil); err != nil || got != "crew.reviewer" {
		t.Fatalf("resolve = %q, %v", got, err)
	}
}

func TestRenderMessageUsesAnBeforeAVowel(t *testing.T) {
	got := RenderMessage("s/8900", "m-1", "hi", "crew-claude", &SessionInfo{Runtime: "antigravity", Cwd: "/w"})
	if !strings.Contains(got, "from s/8900, an Antigravity session in w") {
		t.Fatalf("rendered=%q", got)
	}
}

func TestMessageMarkerMatchesTheTextBeforeAndAfterItWasShortened(t *testing.T) {
	const id = "700cd57755094a9e512e9815cc1b2be7e40a251562f36d03"
	got := RenderMail(Mail{Sender: "crew.lead", MessageID: id, Body: "hi"}, "crew-claude", nil)
	if !strings.HasPrefix(got, "Crew message 700cd5775509 from crew.lead:") {
		t.Fatalf("rendered=%q", got)
	}
	for _, text := range []string{got, "Crew message from crew.lead (crew message " + id + "):\n\nhi"} {
		if !strings.Contains(text, MessageMarker(id)) {
			t.Errorf("marker %q is not in %q", MessageMarker(id), text)
		}
	}
	if MessageMarker("") != "" {
		t.Error("an unknown message has a marker")
	}
}

func TestDescribeNamesTheProject(t *testing.T) {
	for cwd, want := range map[string]string{
		"/home/agent/dev/rusty-dagger":                                 "a Codex session in rusty-dagger",
		"/home/agent/dev/rusty-dagger/.claude/worktrees/worlds-76e8e7": "a Codex session in rusty-dagger",
		`C:\dev\DSH\`: "a Codex session in DSH",
		"":            "a Codex session",
	} {
		if got := article(Describe(SessionInfo{Runtime: "codex", Cwd: cwd})); got != want {
			t.Errorf("%q: %q, want %q", cwd, got, want)
		}
	}
}
