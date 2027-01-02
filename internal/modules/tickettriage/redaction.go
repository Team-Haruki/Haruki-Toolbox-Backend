package tickettriage

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"
)

// The placeholders tell the model what kind of thing was there; prompt.txt
// explains them.
const (
	emailPlaceholder      = "[email]"
	linkPlaceholder       = "[link]"
	secretPlaceholder     = "[secret]"
	datePlaceholder       = "[date]"
	numberPlaceholder     = "[number]"
	longNumberPlaceholder = "[long number]"
)

const (
	// minNumberDigits is the shortest number that is taken out.
	minNumberDigits = 6
	// minLongNumberDigits is more than a QQ or telephone number has, so that the
	// model sees whether a game ID was given.
	minLongNumberDigits = 12
	// minTokenLength is the shortest word of letters and digits that is taken for
	// a password or a code, without a word before it that says so.
	minTokenLength = 8
)

var (
	// The dots of an address may be missing: "name@host" is one as well.
	emailAddress = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+[ \t]?(?:@|[(\[][ \t]?at[ \t]?[)\]])[ \t]?[a-z0-9\-]+(?:[ \t]?(?:\.|[(\[][ \t]?dot[ \t]?[)\]])[ \t]?[a-z0-9\-]+)*`)

	// A link with a scheme, with www, with a path, or whose last label is a common
	// one. It ends at the first character that is not ASCII: Chinese text follows a
	// link without a space.
	link = regexp.MustCompile(`(?i)` +
		`[a-z][a-z0-9+.\-]*://[!-~]*` +
		`|www\.[!-~]+` +
		`|(?:[a-z0-9\-]+\.)+[a-z]{2,}(?::[0-9]+)?/[!-~]*` +
		`|(?:[a-z0-9\-]+\.)+(?:com|net|org|cn|jp|kr|tw|hk|io|me|cc|top|xyz|dev|app|site|club|vip|info|moe|icu|fun|link|live|online|tech|shop|edu|gov|gg|tv|sh|ws|im|pw|ru|uk|us)\b(?::[0-9]+)?(?:[?#][!-~]*)?`)

	// labelledSecret is a word that announces a secret, and what follows it.
	labelledSecret = regexp.MustCompile(`(?i)(` +
		`密码|密碼|口令|引继码|引繼碼|引继id|引繼id|引き?継ぎ?(?:コード|id|パスワード)?|连携码|連携(?:コード|id)|验证码|驗證碼|認証コード|パスワード|` +
		`비밀번호|인계\s?코드|인증\s?번호|` +
		`passwords?|passwd|pwd|passcode|tokens?|secrets?|credentials?|cookies?|api[ _\-]?keys?|密钥|密鑰|秘钥|` +
		`(?:transfer|inherit(?:ance)?|verification|login|auth)[ _\-]?(?:codes?|ids?))` +
		`(["'()\s]*(?::|=|是|为|為|は|는|은|\bis\b|\bwas\b)?["'()\s]*)` +
		`([!-~]+(?:[ \-][a-z0-9]{4}\b)*)`)
	// secretFirst is a secret that is named after it: "abc123 是我的密码".
	secretFirst = regexp.MustCompile(`[!-~]{4,}(\s*(?:就?是|为|為)\s*(?:我|你)?的?(?:旧|舊|新|原)?的?(?:密码|密碼|口令|引继码|引繼碼|验证码|驗證碼))`)
	// ordinaryWord follows "password is" and the like in a sentence about one.
	ordinaryWord = regexp.MustCompile(`(?i)^(?:a|an|the|my|your|not|no|now|too|so|very|still|also|always|wrong|incorrect|correct|right|invalid|valid|expired|lost|gone|missing|required|needed|changed|unknown|empty|weak|strong|ok|and|or|but|to|for|in|on|at|of|from|with|when|what|where|how|why|can|cannot|can't|does|doesn't|did|didn't|has|hasn't|reset|change|recovery|error|problem|issue|page|field|email|mail|never)[.,;:!?)"']*$`)

	// word is a run of what passwords, codes and tokens consist of.
	word = regexp.MustCompile(`[A-Za-z0-9_\-+/=.~!@#$%^&*]{8,}`)
	// namedVersion is a word with digits that says which device or program
	// somebody uses, and helps to understand the ticket.
	namedVersion = regexp.MustCompile(`(?i)^(?:iphone|ipad|ipados|ios|macos|android|harmonyos|hyperos|windows|chrome|safari|firefox|edge|shadowrocket|surge|loon|quantumultx?|stash|http|error|version|build)[\-_]?[0-9]{1,4}(?:[a-z]{1,6})?$`)
	// shortPrefix is a number behind a few letters, such as QQ or ID. The rule for
	// numbers takes it out.
	shortPrefix = regexp.MustCompile(`^[A-Za-z]{1,3}[:_#\-]?[0-9]+$`)

	// digitRun is a number, also one in groups. The text is in NFKC already, so
	// that full width and circled digits are the ordinary ones.
	digitRun = regexp.MustCompile(`\p{Nd}(?:[ \t\-‐‑‒–—―−_.,·・•/\\|*~()+:']{0,3}\p{Nd})*`)
	// dateOrTime is a digitRun that is no secret: 2027-01-02, 1/2 12:30, 12:30:15.
	dateOrTime = regexp.MustCompile(`^(?:(?:20[0-9]{2}[\-/.])?[01]?[0-9][\-/.][0-3]?[0-9](?:[ \t,]{1,2}[0-2]?[0-9]:[0-5][0-9](?::[0-5][0-9])?)?|[0-2]?[0-9]:[0-5][0-9](?::[0-5][0-9])?(?:[ \t]?[\-~–—][ \t]?[0-2]?[0-9]:[0-5][0-9](?::[0-5][0-9])?)?)$`)
)

// redactText returns text in NFKC without mail addresses, links, numbers of six
// or more digits, and what looks like a password, a transfer code or a token. It
// takes out too much rather than too little: what a ticket is about can still be
// seen.
func redactText(text string) string {
	text = strings.ReplaceAll(redact.Text(cleanText(text)), redact.Placeholder, secretPlaceholder)
	text = emailAddress.ReplaceAllLiteralString(text, emailPlaceholder)
	text = link.ReplaceAllLiteralString(text, linkPlaceholder)
	text = labelledSecret.ReplaceAllStringFunc(text, redactLabelled)
	text = secretFirst.ReplaceAllString(text, secretPlaceholder+"$1")
	// Before the numbers, which would cut a code that contains one in two.
	text = word.ReplaceAllStringFunc(text, func(found string) string {
		if looksSecret(found) {
			return secretPlaceholder
		}
		return found
	})
	return digitRun.ReplaceAllStringFunc(text, redactNumber)
}

func redactLabelled(found string) string {
	groups := labelledSecret.FindStringSubmatch(found)
	label, separator, value := groups[1], groups[2], groups[3]
	first, _, _ := strings.Cut(value, " ")
	if first == secretPlaceholder || !strings.ContainsFunc(first, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return found // replaced already, or nothing but punctuation
	}
	switch {
	case strings.ContainsAny(separator, ":="):
	case strings.ContainsAny(first[:1], ",.;!?"), ordinaryWord.MatchString(first):
		return found // the sentence or the next one goes on
	case strings.TrimSpace(separator) != "":
	case isPlainWord(strings.TrimRight(first, `.,;:!?)"'`)):
		// Without anything in between it is just the next word.
		return found
	}
	return label + separator + secretPlaceholder
}

func isPlainWord(text string) bool {
	return caseChanges(text) == 0 && !strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) })
}

// looksSecret judges the parts of a word, since a slash or a dot also joins
// ordinary words. One suspicious part is enough for the whole.
func looksSecret(found string) bool {
	for part := range strings.FieldsFuncSeq(found, func(r rune) bool { return r == '/' || r == '.' }) {
		part = strings.Trim(part, "!-_~*#=+")
		if len(part) < minTokenLength || namedVersion.MatchString(part) || shortPrefix.MatchString(part) {
			continue
		}
		if strings.ContainsAny(part, "0123456789") && strings.ContainsFunc(part, unicode.IsLetter) {
			return true
		}
		if len(part) >= 32 || len(part) >= 12 && caseChanges(part) >= 3 {
			return true // no word of any language
		}
	}
	return false
}

// caseChanges counts where a small letter is followed by a capital one. Names
// like QuantumultX have one or two.
func caseChanges(text string) int {
	changes := 0
	previous := rune(0)
	for _, r := range text {
		if unicode.IsLower(previous) && unicode.IsUpper(r) {
			changes++
		}
		previous = r
	}
	return changes
}

func redactNumber(run string) string {
	digits := countDigits(run)
	switch {
	case digits < minNumberDigits && !isIPv4(run):
		return run
	case dateOrTime.MatchString(run):
		return datePlaceholder
	case digits >= minLongNumberDigits:
		return longNumberPlaceholder
	default:
		return numberPlaceholder
	}
}

var ipv4 = regexp.MustCompile(`^(?:[0-9]{1,3}\.){3}[0-9]{1,3}$`)

func isIPv4(run string) bool { return ipv4.MatchString(run) }

func countDigits(text string) int {
	digits := 0
	for _, r := range text {
		if unicode.Is(unicode.Nd, r) {
			digits++
		}
	}
	return digits
}
