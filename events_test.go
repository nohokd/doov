package main

import (
	"strings"
	"testing"
)

// Synthetic `opencode --standalone run --format json` records. The first
// step has its own text; neither that text nor the tool output is an answer.
const toolStep = `{"type":"step_start","timestamp":1700000000000,"sessionID":"ses_1","part":{"id":"prt_1","sessionID":"ses_1","messageID":"msg_1","type":"step-start"}}
{"type":"text","timestamp":1700000000001,"sessionID":"ses_1","part":{"id":"prt_2","sessionID":"ses_1","messageID":"msg_1","type":"text","text":"I will inspect the file."}}
{"type":"tool_use","timestamp":1700000000002,"sessionID":"ses_1","part":{"id":"prt_3","sessionID":"ses_1","messageID":"msg_1","type":"tool","callID":"call_1","tool":"read","state":{"status":"completed","input":{"filePath":"/src/ordinary.go"},"output":"untrusted content"}}}
{"type":"step_finish","timestamp":1700000000003,"sessionID":"ses_1","part":{"id":"prt_4","sessionID":"ses_1","messageID":"msg_1","type":"step-finish","reason":"tool-calls","cost":0.01,"tokens":{"input":12,"output":4,"cache":{"read":1,"write":0}}}}
`

const finalStart = `{"type":"step_start","timestamp":1700000000010,"sessionID":"ses_1","part":{"id":"prt_5","sessionID":"ses_1","messageID":"msg_2","type":"step-start"}}
`
const finalText = `{"type":"text","timestamp":1700000000011,"sessionID":"ses_1","part":{"id":"prt_6","sessionID":"ses_1","messageID":"msg_2","type":"text","text":"{\"Verdict\":\"OK\",\"Findings\":[],\"Resolved\":[]}"}}
`
const finalStop = `{"type":"step_finish","timestamp":1700000000012,"sessionID":"ses_1","part":{"id":"prt_7","sessionID":"ses_1","messageID":"msg_2","type":"step-finish","reason":"stop","cost":0.02,"tokens":{"input":34,"output":10}}}
`
const cleanReview = finalStart + finalText + finalStop

func TestOpenCodeSteps(t *testing.T) {
	text, usage, err := events([]byte(toolStep + cleanReview))
	must(t, err)
	if text != `{"Verdict":"OK","Findings":[],"Resolved":[]}` || len(usage) != 2 ||
		usage[0].Cost != 0.01 || usage[1].Cost != 0.02 || !strings.Contains(string(usage[0].Tokens), `"read":1`) {
		t.Fatal(text, usage)
	}
	for name, data := range map[string]string{
		"no start":           finalText + finalStop,
		"no finish":          finalStart + finalText,
		"nested":             finalStart + cleanReview,
		"two outputs":        finalStart + finalText + finalText + finalStop,
		"two finishes":       cleanReview + finalStop,
		"second answer":      cleanReview + cleanReview,
		"trailing text":      cleanReview + finalText,
		"unfinished tool":    toolStep,
		"empty final":        toolStep + finalStart + finalStop,
		"blank final":        strings.Replace(cleanReview, `{\"Verdict\":\"OK\",\"Findings\":[],\"Resolved\":[]}`, ` \t`, 1),
		"tool in final":      strings.Replace(toolStep, "tool-calls", "stop", 1),
		"failed tool":        strings.Replace(toolStep, "completed", "error", 1) + cleanReview,
		"unknown event":      finalStart + `{"type":"unexpected"}` + "\n" + finalText + finalStop,
		"error":              `{"type":"error","error":{"name":"APIError"}}` + "\n" + cleanReview,
		"session error":      toolStep + `{"type":"session.error","sessionID":"ses_1"}` + "\n" + cleanReview,
		"late error":         cleanReview + `{"type":"session.error"}`,
		"other session":      toolStep + strings.ReplaceAll(cleanReview, "ses_1", "ses_2"),
		"part mismatch":      strings.Replace(cleanReview, "ses_1", "ses_2", 1),
		"message mismatch":   strings.Replace(cleanReview, "msg_2", "msg_3", 1),
		"wrong part":         strings.Replace(cleanReview, "step-finish", "step-start", 1),
		"no reason":          strings.Replace(cleanReview, `"reason":"stop",`, "", 1),
		"duplicate reason":   strings.Replace(cleanReview, `"reason"`, `"reason":"length","Reason"`, 1),
		"duplicate type":     strings.Replace(cleanReview, `"type"`, `"type":"error","type"`, 1),
		"malformed trailing": cleanReview + `{`,
	} {
		t.Run(name, func(t *testing.T) {
			if text, _, err := events([]byte(data)); err == nil || text != "" {
				t.Fatal("accepted ambiguous stream", text)
			}
		})
	}
	for _, reason := range []string{"", "length", "tool-calls", "error", "content-filter", "unknown"} {
		data := toolStep + strings.Replace(cleanReview, `"stop"`, `"`+reason+`"`, 1)
		if text, u, err := events([]byte(data)); err == nil || text != "" || len(u) != 2 {
			t.Errorf("finish %q: text=%q usage=%v err=%v", reason, text, u, err)
		}
	}
}
