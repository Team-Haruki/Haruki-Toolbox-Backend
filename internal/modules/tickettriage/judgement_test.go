package tickettriage

import (
	"errors"
	"strings"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/tickettriage"
)

func TestParseAnswer(t *testing.T) {
	const valid = `{"topic":"upload_failed","action":"ask","missing":["time","error_text","time"],"language":"zh-Hans","summary":" 上传失败 "}`
	got, err := parseAnswer(valid)
	if err != nil || got.topic != topicUploadFailed || got.action != actionAsk || strings.Join(got.missing, ",") != "error_text,time" ||
		got.language != languageSimplifiedChinese || got.summary != "上传失败" {
		t.Fatalf("parseAnswer = %+v, %v", got, err)
	}
	if got, err = parseAnswer(strings.Replace(valid, " 上传失败 ", "QQ 12345678 的 a@example.com", 1)); err != nil || got.summary != "QQ [number] 的 [email]" {
		t.Errorf("summary with a number and an address = %q, %v", got.summary, err)
	}
	if got, err = parseAnswer(strings.Replace(valid, " 上传失败 ", strings.Repeat("a@b ", maxSummaryRunes/4), 1)); err != nil || len(got.summary) != maxSummaryRunes {
		t.Errorf("summary that grows = %q, %v", got.summary, err)
	}
	if got, err = parseAnswer(strings.Replace(valid, " 上传失败 ", strings.Repeat("字", maxSummaryRunes), 1)); err != nil {
		t.Errorf("longest summary: %v", err)
	}

	with := func(old, changed string) string {
		if !strings.Contains(valid, old) {
			t.Fatalf("%s is not in the answer", old)
		}
		return strings.Replace(valid, old, changed, 1)
	}
	for name, tc := range map[string]struct {
		content string
		want    failure
	}{
		"empty":                     {"", failAnswerFormat},
		"no JSON":                   {"这张工单是上传失败", failAnswerFormat},
		"null":                      {"null", failAnswerFormat},
		"array":                     {"[" + valid + "]", failAnswerFormat},
		"in a code block":           {"```json\n" + valid + "\n```", failAnswerFormat},
		"two objects":               {valid + valid, failAnswerFormat},
		"text after it":             {valid + " ok", failAnswerFormat},
		"extra field":               {with(`{"topic"`, `{"reply":"好的","topic"`), failAnswerFormat},
		"field twice":               {with(`{"topic"`, `{"topic":"bug","topic"`), failAnswerFormat},
		"field in another case":     {with(`"topic"`, `"Topic"`), failAnswerFormat},
		"field missing":             {with(`"language":"zh-Hans",`, ``), failAnswerFormat},
		"field null":                {with(`"zh-Hans"`, `null`), failAnswerFormat},
		"missing details null":      {with(`["time","error_text","time"]`, `null`), failAnswerFormat},
		"topic of another type":     {with(`"upload_failed"`, `1`), failAnswerFormat},
		"broken UTF-8":              {with(`上传失败`, "\xff"), failAnswerFormat},
		"half a surrogate pair":     {with(`上传失败`, `\ud800`), failAnswerFormat},
		"unknown topic":             {with(`upload_failed`, `refund`), failAnswerTopic},
		"topic in another case":     {with(`upload_failed`, `Upload_failed`), failAnswerTopic},
		"topic empty":               {with(`upload_failed`, ``), failAnswerTopic},
		"unknown action":            {with(`"ask"`, `"delete"`), failAnswerAction},
		"unknown detail":            {with(`"error_text"`, `"password"`), failAnswerMissing},
		"unknown language":          {with(`zh-Hans`, `zh`), failAnswerLanguage},
		"summary too long":          {with(`上传失败`, strings.Repeat("字", maxSummaryRunes+1)), failAnswerSummary},
		"summary on two lines":      {with(`上传失败`, `上传\n失败`), failAnswerSummary},
		"control character":         {with(`上传失败`, `上传\u0007失败`), failAnswerSummary},
		"text in the other order":   {with(`上传失败`, `上传\u202e失败`), failAnswerSummary},
		"isolated text":             {with(`上传失败`, `上传\u2066失败`), failAnswerSummary},
		"invisible character":       {with(`上传失败`, `上传\u200b失败`), failAnswerSummary},
		"line separator":            {with(`上传失败`, `上传\u2028失败`), failAnswerSummary},
		"private character":         {with(`上传失败`, `上传\ue000失败`), failAnswerSummary},
		"everything nested deeply":  {strings.Repeat("[", 100_000), failAnswerFormat},
		"action close with a topic": {with(`"upload_failed","action":"ask"`, `"no_value","action":"关闭"`), failAnswerAction},
	} {
		got, err := parseAnswer(tc.content)
		if !errors.Is(err, tc.want) || got.topic != "" || got.summary != "" {
			t.Errorf("%s: parseAnswer = %+v, %v; want %s", name, got, err, tc.want)
		}
	}
}

func TestDecide(t *testing.T) {
	empty, problem := ticketText{Subject: "?", Message: "1"}, ticketText{Subject: "上传失败", Message: "1"}
	for _, tc := range []struct {
		name            string
		text            ticketText
		topic, language string
		chosen          string
		missing         []string
		urgent          bool
		want            string
	}{
		{"answer", problem, topicHowToUpload, "zh-Hans", "answer", nil, false, "answer"},
		{"answer in traditional Chinese", problem, topicHowToGrant, "zh-Hant", "answer", nil, false, "answer"},
		{"answer in English", problem, topicBotCannotQuery, "en", "answer", nil, false, "answer"},
		{"answer with a missing detail", problem, topicBotCannotQuery, "en", "answer", []string{"bot"}, false, "answer"},
		{"answer in Japanese", problem, topicHowToUpload, "ja", "answer", nil, false, "human"},
		{"answer in an unknown language", problem, topicHowToUpload, "other", "answer", nil, false, "human"},
		{"answer to a failed upload", problem, topicUploadFailed, "zh-Hans", "answer", nil, false, "human"},
		{"answer to something unclear", problem, topicUnclear, "zh-Hans", "answer", nil, false, "human"},
		{"answer to nothing", empty, topicNoValue, "zh-Hans", "answer", nil, false, "human"},
		{"ask", problem, topicUploadFailed, "zh-Hans", "ask", []string{"error_text"}, false, "ask"},
		{"ask about something unclear", problem, topicUnclear, "en", "ask", []string{"steps"}, false, "ask"},
		{"ask for nothing", problem, topicUploadFailed, "zh-Hans", "ask", nil, false, "human"},
		{"ask in Korean", problem, topicUploadFailed, "ko", "ask", []string{"error_text"}, false, "human"},
		{"ask about nothing", empty, topicNoValue, "zh-Hans", "ask", []string{"steps"}, false, "human"},
		{"close", empty, topicNoValue, "zh-Hans", "close", nil, false, "close"},
		{"close in no language", empty, topicNoValue, "other", "close", nil, false, "close"},
		{"close although the subject says something", problem, topicNoValue, "zh-Hans", "close", nil, false, "human"},
		{"close something unclear", empty, topicUnclear, "zh-Hans", "close", nil, false, "human"},
		{"close a failed upload", empty, topicUploadFailed, "zh-Hans", "close", nil, false, "human"},
		{"close something urgent", empty, topicNoValue, "zh-Hans", "close", nil, true, "human"},
		{"nothing, but not closed", empty, topicNoValue, "zh-Hans", "human", nil, false, "human"},
		{"urgent question", problem, topicHowToUpload, "zh-Hans", "answer", nil, true, "answer"},
		{"urgent failure", problem, topicUploadFailed, "zh-Hans", "ask", []string{"time"}, true, "human"},
		{"model wants a person", problem, topicHowToUpload, "zh-Hans", "human", nil, false, "human"},
		{"longest text", ticketText{Message: strings.Repeat("字", maxJudgedRunes)}, topicHowToUpload, "zh-Hans", "answer", nil, false, "answer"},
		{"long text", ticketText{Subject: "字", Message: strings.Repeat("字", maxJudgedRunes)}, topicHowToUpload, "zh-Hans", "answer", nil, false, "human"},
	} {
		judged := judgement{topic: tc.topic, action: tickettriage.SuggestedAction(tc.chosen), missing: tc.missing, language: tc.language}
		if got := decide(tc.text, tc.urgent, judged); string(got) != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	// These are for a person whatever the model chooses.
	for _, topic := range []string{topicBug, topicFeature, topicAppealOrAccount, topicOther, topicQQHeld} {
		for _, action := range actions {
			judged := judgement{topic: topic, action: tickettriage.SuggestedAction(action), missing: []string{"time"}, language: languageSimplifiedChinese}
			if got := decide(empty, false, judged); got != actionHuman {
				t.Errorf("%s with %s: %s", topic, action, got)
			}
		}
	}
}

func TestSaysNothing(t *testing.T) {
	for _, tc := range []struct {
		subject, message string
		want             bool
	}{
		{"?", "1", true},
		{"。。。", "???", true},
		{"asdf", "qwer", true},
		{"测试", "test", true},
		{"你好", "在", true},
		{"嗯嗯", "66666", true},
		{"哈哈哈哈", "😀😀😀", true},
		{"\u200b", "\u202e1", true},
		{"上传失败", "1", false},
		{"1", "登入", false},
		{"ＱＱ", "1", false},
		{"Ｌｏｇｉｎ", ".", false},
		{"log\u200bin", ".", false},
		{"嗯", "404", false},
		{"啊", "E1002", false},
		{"啊", "err_closed", false},
		{"啊", "12345678", false},
		{"啊", "1234 5678 9012", false},
		{"点不动", ".", false},
		{"沒反應", ".", false},
		{"救命", ".", false},
		{"HELP", "", false},
		{"助けて", "", false},
		{"도와주세요", "", false},
		{"今天天气很好我想出去走走看看外面风景", "啊啊", false}, // long enough to say something
		{"a b c d e f g h i j", "1 2 3 4 5 6 7 8 9", false},
	} {
		if got := saysNothing(tc.subject, tc.message); got != tc.want {
			t.Errorf("saysNothing(%q, %q) = %v", tc.subject, tc.message, got)
		}
	}
	// Exactly at the limit, in letters that mean nothing.
	if !saysNothing(strings.Repeat("z", minLetters-1), "!!!") || saysNothing(strings.Repeat("z", minLetters-1), "z") {
		t.Error("the limit is not where it should be")
	}
}

func TestNearlySame(t *testing.T) {
	const text = "机器人查不到我的卡牌数据，已经授权过了，请帮我看一下是什么原因"
	for _, tc := range []struct {
		name, a, b string
		want       bool
	}{
		{"same", text, text, true},
		{"other punctuation and spaces", text, "机器人 查不到我的卡牌数据 已经授权过了 请帮我看一下是什么原因！！", true},
		{"full width", "ABC登录出错", "ＡＢＣ登录出错", true},
		{"upper case", "Cannot log in", "CANNOT LOG IN", true},
		{"one more character", text, text + "呢", true},
		{"half of it", text, "机器人查不到我的卡牌数据", false},
		{"other game account", text + "1234567890123456", text + "1234567890123457", false},
		{"short and different", "上传失败", "上传成功", false},
		{"one character", "啊", "哦", false},
		{"empty and not", "", text, false},
	} {
		if nearlySame(tc.a, tc.b) != tc.want || nearlySame(tc.b, tc.a) != tc.want {
			t.Errorf("%s: want %v", tc.name, tc.want)
		}
	}
}
