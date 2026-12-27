package voice

import (
	"testing"

	"github.com/bowmanjd/attache/internal/prompts"
)

func TestStopPhrases(t *testing.T) {
	phrases := parseStopPhrases(prompts.New("").Render("voice-stop-phrases", nil))
	for _, tc := range []struct {
		text  string
		asked bool
		want  stopAction
	}{
		{"Stop.", false, stopWork},
		{"Stop. Stop. Yeah, why does it keep continuing the conversation? I think we need to give it a tool to hang.", false, stopWork},
		{"stop stop stop", false, stopWork},
		{"Oh, stop it, please.", false, stopWork},
		{"Hey Jarvis, stop.", false, stopWork},
		{"Hey Jarvis stop", false, stopWork},
		{"Jarvis, shut up", false, stopWork},
		{"Shut up already", false, stopWork},
		{"When does the IKEA in Baltimore open? Oh, never mind.", false, stopWork},
		{"Never mind I found it", false, stopWork},
		{"I wasn't talking to you", false, stopWork},
		{"Not you, Jarvis.", false, stopWork},
		{"That’s enough.", false, stopWork},
		{"Cancel that.", true, stopWork},
		{"Wait.", false, stopWork},

		{"Thanks.", false, stopListening},
		{"Okay, thank you.", false, stopListening},
		{"That's all.", true, stopListening},
		{"Goodbye, Atty", false, stopListening},
		{"No.", false, stopListening},
		{"Okay", false, stopListening},

		{"No.", true, notStop},
		{"Okay.", true, notStop},
		{"No thanks", true, notStop},
		{"Yes, thank you.", true, notStop},
		{"Stop the music", false, notStop},
		{"Stop the timer.", false, notStop},
		{"Cancel my timer", false, notStop},
		{"Stop listening to the kids' playlist", false, notStop},
		{"Thanks, and what time is it?", false, notStop},
		{"Wait, what about tomorrow?", false, notStop},
		{"Enough about otters", false, notStop},
		{"What time does the store stop selling bread?", false, notStop},
		{"Was that I", false, notStop},
		{"...", false, notStop},
	} {
		if got := phrases.match(tc.text, tc.asked); got != tc.want {
			t.Errorf("match(%q, asked=%v) = %d, want %d", tc.text, tc.asked, got, tc.want)
		}
	}
}
