package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestImagesInRequests(t *testing.T) {
	msgs := []Message{{Role: RoleUser, Text: "what is this?", Images: []Image{{MediaType: "image/png", Path: "/tmp/x.png", Data: "iVBORw0KGgo="}}}}

	oa, _ := json.Marshal(toOpenAIMessages("", msgs))
	if !strings.Contains(string(oa), `"image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}`) || !strings.Contains(string(oa), `"type":"text"`) {
		t.Fatalf("openai: %s", oa)
	}
	an, _ := json.Marshal(toAnthropicMessages(msgs))
	if !strings.Contains(string(an), `"type":"image"`) || !strings.Contains(string(an), `"media_type":"image/png"`) || !strings.Contains(string(an), `"data":"iVBORw0KGgo="`) {
		t.Fatalf("anthropic: %s", an)
	}
	if got := lastUserText(msgs); !strings.Contains(got, "[Attached image: /tmp/x.png]") {
		t.Fatalf("cli: %q", got)
	}
}
