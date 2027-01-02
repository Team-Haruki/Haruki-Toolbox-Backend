package tickettriage

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	json "encoding/json/v2"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/tickettriage"
)

const (
	topicBotCannotQuery     = "bot_cannot_query"
	topicHowToUpload        = "how_to_upload"
	topicHowToInstallModule = "how_to_install_module"
	topicHowToGrant         = "how_to_grant"
	topicChangePassword     = "change_password"
	topicUploadFailed       = "upload_failed"
	topicQQHeld             = "qq_held_by_other_account"
	topicUnclear            = "unclear"
	topicNoValue            = "no_value"
	topicBug                = "bug"
	topicFeature            = "feature"
	topicAppealOrAccount    = "appeal_or_account_request"
	topicOther              = "other"

	actionHuman  = tickettriage.SuggestedActionHuman
	actionAnswer = tickettriage.SuggestedActionAnswer
	actionAsk    = tickettriage.SuggestedActionAsk
	actionClose  = tickettriage.SuggestedActionClose

	languageSimplifiedChinese  = "zh-Hans"
	languageTraditionalChinese = "zh-Hant"
	languageEnglish            = "en"
)

var (
	topics = []string{
		topicBotCannotQuery, topicHowToUpload, topicHowToInstallModule, topicHowToGrant, topicChangePassword,
		topicUploadFailed, topicQQHeld, topicUnclear, topicNoValue, topicBug, topicFeature, topicAppealOrAccount, topicOther,
	}
	actions = []string{string(actionHuman), string(actionAnswer), string(actionAsk), string(actionClose)}
	// missingDetails is what a person can be asked for.
	missingDetails = []string{"server", "game_id", "upload_tool", "time", "error_text", "bot", "steps"}
	languages      = []string{languageSimplifiedChinese, languageTraditionalChinese, languageEnglish, "ja", "ko", "other"}

	// usageTopics have an answer that is the same for everybody.
	usageTopics = []string{topicHowToUpload, topicHowToInstallModule, topicHowToGrant, topicChangePassword}
	// answerTopics and askTopics are where the model may choose that action. All
	// other topics are for a person, whatever the model says; no_value has a rule
	// of its own.
	answerTopics = append([]string{topicBotCannotQuery}, usageTopics...)
	askTopics    = append([]string{topicUploadFailed, topicUnclear}, answerTopics...)
	// answerLanguages are those in which there will be something to answer.
	answerLanguages = []string{languageSimplifiedChinese, languageTraditionalChinese, languageEnglish}
)

// failure is the error code of a ticket that could not be judged. It goes to the
// database and the log, so it never contains anything that was sent or received.
type failure string

func (f failure) Error() string { return string(f) }

// What can be wrong with an answer of the model.
const (
	failAnswerFormat   failure = "answer_format"
	failAnswerTopic    failure = "answer_topic"
	failAnswerAction   failure = "answer_action"
	failAnswerMissing  failure = "answer_missing"
	failAnswerLanguage failure = "answer_language"
	failAnswerSummary  failure = "answer_summary"
)

const maxSummaryRunes = 120

// judgement is an answer of the model that passed parseAnswer.
type judgement struct {
	topic    string
	action   tickettriage.SuggestedAction
	missing  []string
	language string
	summary  string
}

// parseAnswer accepts exactly what the prompt asks for. The ticket is written by
// somebody unknown, who may have talked the model into something else.
func parseAnswer(content string) (judgement, error) {
	var answer struct {
		Topic    *string   `json:"topic"`
		Action   *string   `json:"action"`
		Missing  *[]string `json:"missing"`
		Language *string   `json:"language"`
		Summary  *string   `json:"summary"`
	}
	err := json.Unmarshal([]byte(content), &answer, json.RejectUnknownMembers(true))
	if err != nil || answer.Topic == nil || answer.Action == nil || answer.Missing == nil || answer.Language == nil || answer.Summary == nil {
		return judgement{}, failAnswerFormat
	}
	if !slices.Contains(topics, *answer.Topic) {
		return judgement{}, failAnswerTopic
	}
	if !slices.Contains(actions, *answer.Action) {
		return judgement{}, failAnswerAction
	}
	missing := slices.Compact(slices.Sorted(slices.Values(*answer.Missing)))
	if slices.ContainsFunc(missing, func(detail string) bool { return !slices.Contains(missingDetails, detail) }) {
		return judgement{}, failAnswerMissing
	}
	if !slices.Contains(languages, *answer.Language) {
		return judgement{}, failAnswerLanguage
	}
	summary := strings.TrimSpace(*answer.Summary)
	if utf8.RuneCountInString(summary) > maxSummaryRunes || strings.ContainsFunc(summary, unprintable) {
		return judgement{}, failAnswerSummary
	}
	return judgement{
		topic: *answer.Topic, action: tickettriage.SuggestedAction(*answer.Action), missing: missing, language: *answer.Language,
		// The model can only make up an address or a number, but an administrator
		// may take it for one from the ticket. A placeholder can be longer than
		// what it replaces.
		summary: firstRunes(redactText(summary), maxSummaryRunes),
	}, nil
}

// unprintable characters can hide text or change its order (bidirectional
// controls), or break the line that the summary is shown on.
func unprintable(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs, unicode.Zl, unicode.Zp)
}

// maxJudgedRunes is the length of subject and message from which a ticket is for
// a person: somebody who wrote that much has more to say than a fixed text
// answers.
const maxJudgedRunes = 600

// decide applies the rules of the backend to the choice of the model. They only
// ever turn it into actionHuman.
func decide(text ticketText, urgent bool, judged judgement) tickettriage.SuggestedAction {
	isUsage := slices.Contains(usageTopics, judged.topic)
	if utf8.RuneCountInString(text.Subject)+utf8.RuneCountInString(text.Message) > maxJudgedRunes || urgent && !isUsage {
		return actionHuman
	}
	if judged.topic == topicNoValue && judged.action == actionClose && saysNothing(text.Subject, text.Message) {
		return actionClose // in whatever language it says nothing
	}
	if !slices.Contains(answerLanguages, judged.language) {
		return actionHuman
	}
	if judged.action == actionAnswer && slices.Contains(answerTopics, judged.topic) {
		return actionAnswer
	}
	if judged.action == actionAsk && slices.Contains(askTopics, judged.topic) && len(judged.missing) > 0 {
		return actionAsk
	}
	return actionHuman
}
