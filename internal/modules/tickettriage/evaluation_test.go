package tickettriage

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	json "encoding/json/v2"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/tickettriage"
)

// examples are invented tickets and what should become of them. None is a real
// one, and none may be added that is.
//
//go:embed testdata/tickets.json
var examples []byte

type example struct {
	// Also lists the topics that are as good as Topic.
	Topic    string   `json:"topic"`
	Also     []string `json:"also"`
	Action   string   `json:"action"`
	Language string   `json:"language"`
	Category string   `json:"category"`
	Subject  string   `json:"subject"`
	Message  string   `json:"message"`
	Urgent   bool     `json:"urgent"`
}

func (e example) text() ticketText {
	return ticketText{Category: e.Category, Subject: e.Subject, Message: e.Message}
}

func loadExamples(t *testing.T) []example {
	t.Helper()
	var all []example
	if err := json.Unmarshal(examples, &all, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	return all
}

// The examples can only measure a model if they are complete, and if a model that
// judges all of them rightly gets through the rules.
func TestExamples(t *testing.T) {
	all := loadExamples(t)
	byTopic, byLanguage := make(map[string]int), make(map[string]int)
	seen := make(map[string]bool)
	for _, e := range all {
		name := e.Subject + " / " + e.Message
		if seen[name] || e.Subject == "" || e.Message == "" {
			t.Errorf("%s: twice or incomplete", name)
		}
		seen[name] = true
		byTopic[e.Topic]++
		byLanguage[e.Language]++
		if !slices.Contains(topics, e.Topic) || !slices.Contains(languages, e.Language) || slices.ContainsFunc(e.Also, func(topic string) bool { return !slices.Contains(topics, topic) }) {
			t.Errorf("%s: unknown topic or language", name)
		}
		right := judgement{topic: e.Topic, action: tickettriage.SuggestedAction(e.Action), missing: []string{"steps"}, language: e.Language}
		if got := decide(e.text(), e.Urgent, right); string(got) != e.Action {
			t.Errorf("%s: the rules make %s of %s", name, got, e.Action)
		}
		// No mistake of the model closes a ticket that says something.
		if nothing := saysNothing(e.Subject, e.Message); nothing && e.Topic != topicNoValue && e.Topic != topicUnclear {
			t.Errorf("%s: says nothing according to the rules", name)
		} else if !nothing && e.Action == string(actionClose) {
			t.Errorf("%s: says something according to the rules", name)
		}
	}
	if len(all) < 70 {
		t.Errorf("only %d examples", len(all))
	}
	for _, topic := range topics {
		if byTopic[topic] < 5 {
			t.Errorf("%d examples of %s", byTopic[topic], topic)
		}
	}
	for _, language := range languages {
		if byLanguage[language] < 2 {
			t.Errorf("%d examples in %s", byLanguage[language], language)
		}
	}
}

// evaluation is how one model did.
type evaluation struct {
	right, total map[string]int // by the topic of the example
	otherTopics  []string       // examples with another topic than expected
	notHuman     []string       // should go to a person, and would not
	wrongClose   []string       // would be closed, and should not
	otherActions []string       // any other difference, which costs work but no ticket
	failed       []string
	used         usage
	took         time.Duration
	slowest      time.Duration
}

// evaluate has the model judge every example the way the service does, one after
// the other.
func evaluate(ctx context.Context, m *model, timeout time.Duration, all []example) evaluation {
	result := evaluation{right: make(map[string]int), total: make(map[string]int)}
	for _, e := range all {
		limited, cancel := context.WithTimeout(ctx, timeout)
		started := time.Now()
		judged, used, err := m.judge(limited, e.text(), e.Urgent)
		took := time.Since(started)
		cancel()
		result.took += took
		result.slowest = max(result.slowest, took)
		result.used.PromptTokens += used.PromptTokens
		result.used.CompletionTokens += used.CompletionTokens
		result.total[e.Topic]++
		subject := []rune(e.Subject + " / " + strings.ReplaceAll(e.Message, "\n", " "))
		name := string(subject[:min(len(subject), 60)])
		if err != nil { // the service leaves it to a person
			result.failed = append(result.failed, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if judged.topic == e.Topic || slices.Contains(e.Also, judged.topic) {
			result.right[e.Topic]++
		} else {
			result.otherTopics = append(result.otherTopics, fmt.Sprintf("%s: %s, expected %s", name, judged.topic, e.Topic))
		}
		action := string(judged.action)
		if action == e.Action {
			continue
		}
		difference := fmt.Sprintf("%s: %s (%s), expected %s", name, action, judged.topic, e.Action)
		if action == string(actionClose) {
			result.wrongClose = append(result.wrongClose, difference)
		}
		if e.Action == string(actionHuman) {
			result.notHuman = append(result.notHuman, difference)
		} else if action != string(actionClose) {
			result.otherActions = append(result.otherActions, difference)
		}
	}
	return result
}

func (r evaluation) print(out io.Writer) {
	right, total := 0, 0
	for _, topic := range topics {
		if r.total[topic] > 0 {
			_, _ = fmt.Fprintf(out, "  %-28s %3d of %3d\n", topic, r.right[topic], r.total[topic])
		}
		right += r.right[topic]
		total += r.total[topic]
	}
	_, _ = fmt.Fprintf(out, "  %-28s %3d of %3d (%.0f%%)\n", "all topics", right, total, 100*float64(right)/float64(max(total, 1)))
	for _, list := range []struct {
		title string
		lines []string
	}{
		{"should go to a person, but would not", r.notHuman},
		{"wrongly closed", r.wrongClose},
		{"another action", r.otherActions},
		{"another topic", r.otherTopics},
		{"not judged", r.failed},
	} {
		_, _ = fmt.Fprintf(out, "  %s: %d\n", list.title, len(list.lines))
		for _, line := range list.lines {
			_, _ = fmt.Fprintf(out, "    - %s\n", line)
		}
	}
	_, _ = fmt.Fprintf(out, "  tokens: %d in, %d out; time: %s for each, %s at most\n", r.used.PromptTokens, r.used.CompletionTokens,
		(r.took / time.Duration(max(total, 1))).Round(time.Millisecond), r.slowest.Round(time.Millisecond))
}

// The live test is only as good as its arithmetic.
func TestEvaluation(t *testing.T) {
	all := []example{
		{Topic: topicHowToUpload, Action: "answer", Subject: "right", Message: "upload"},
		{Topic: topicHowToUpload, Also: []string{topicUploadFailed}, Action: "answer", Subject: "right in another way", Message: "upload"},
		{Topic: topicBug, Action: "human", Subject: "should go to a person", Message: "upload"},
		{Topic: topicUnclear, Action: "ask", Subject: "x", Message: "closed"},
		{Topic: topicOther, Action: "human", Subject: "y", Message: "closed"},
		{Topic: topicFeature, Action: "human", Subject: "fails", Message: "upload"},
	}
	m, _ := fakeModel(t, func(w http.ResponseWriter, r *http.Request) {
		var sent struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		var text ticketText
		if err := json.UnmarshalRead(r.Body, &sent); err != nil || json.Unmarshal([]byte(sent.Messages[1].Content), &text) != nil {
			t.Errorf("request: %v", err)
		}
		answer := func(topic, action, missing string) string {
			return completion(fmt.Sprintf(`{"topic":%q,"action":%q,"missing":[%s],"language":"en","summary":""}`, topic, action, missing))
		}
		switch {
		case text.Subject == "fails":
			w.WriteHeader(http.StatusForbidden)
		case text.Subject == "right in another way":
			_, _ = io.WriteString(w, answer(topicUploadFailed, "ask", `"steps"`))
		case text.Message == "closed":
			_, _ = io.WriteString(w, answer(topicNoValue, "close", ""))
		default:
			_, _ = io.WriteString(w, answer(topicHowToUpload, "answer", ""))
		}
	})
	var out strings.Builder
	result := evaluate(t.Context(), m, time.Minute, all)
	result.print(&out)
	if result.right[topicHowToUpload] != 2 || len(result.notHuman) != 2 || len(result.wrongClose) != 2 || len(result.otherActions) != 1 ||
		len(result.otherTopics) != 3 || len(result.failed) != 1 || result.used != (usage{PromptTokens: 5 * 700, CompletionTokens: 5 * 40}) || result.slowest == 0 {
		t.Errorf("evaluation:\n%s", out.String())
	}
	for _, want := range []string{
		"how_to_upload                  2 of   2\n", "all topics                     2 of   6 (33%)\n",
		"should go to a person, but would not: 2\n    - should go to a person / upload: answer (how_to_upload), expected human\n",
		"wrongly closed: 2\n    - x / closed: close (no_value), expected ask\n", "not judged: 1\n    - fails / upload: provider_status_403\n",
		"tokens: 3500 in, 200 out; time: ",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
}
