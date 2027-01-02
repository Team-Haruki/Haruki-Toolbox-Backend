package tickettriage

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// minLetters is how many letters and digits subject and message need together to
// say something whatever they are.
const minLetters = 20

// minGameIDDigits is less than any game ID has, and more than most fingers hit by
// accident.
const minGameIDDigits = 8

var (
	// errorCode matches what an error message may be known by: 404, E1002,
	// ERR_FAILED, 0x80070005.
	errorCode = regexp.MustCompile(`(?i)(?:^|[^0-9a-z])(?:[45][0-9]{2}|[a-z]{1,4}[-_]?[0-9]{3,}|err[a-z]*_[a-z_]+|0x[0-9a-f]+)(?:[^0-9a-z]|$)`)

	// problemWords name a thing or a trouble that a ticket can be about. One of
	// them is enough to leave the ticket to a person: to close a ticket that says
	// something is worse than to show an administrator one that does not. Like the
	// text they are compared with, they are in lower case and NFKC.
	problemWords = []string{
		// Chinese, simplified and traditional
		"上传", "上傳", "下载", "下載", "抓包", "模块", "模塊", "模組", "脚本", "腳本", "证书", "證書", "教程", "教學",
		"绑", "綁", "登录", "登入", "登陆", "登陸", "注册", "註冊", "密码", "密碼", "验证", "驗證", "邮", "郵", "信箱",
		"授权", "授權", "权限", "權限", "机器人", "機器人", "账号", "帐号", "帳號", "账户", "帳戶", "头像", "頭像", "昵称", "暱稱",
		"查询", "查詢", "查不", "数据", "數據", "資料", "资料", "游戏", "遊戲", "区服", "日服", "国服", "國服", "台服", "韩服", "韓服", "国际服", "國際服",
		"引继", "引繼", "卡", "榜", "分数", "分數", "赞助", "贊助", "付款", "退款", "支付", "合作",
		"错", "錯", "失败", "失敗", "异常", "異常", "报", "報", "崩", "闪退", "閃退", "白屏", "黑屏", "坏", "壞", "丢", "丟", "没有", "沒有", "无", "無", "超时", "逾時",
		"封", "禁", "申诉", "申訴", "投诉", "投訴", "删", "刪", "注销", "註銷", "盗", "盜", "泄", "洩", "漏洞", "举报", "舉報",
		"建议", "建議", "希望", "增加", "新增", "改", "换", "換", "解", "取消", "更新",
		"怎么", "怎麼", "怎样", "怎樣", "如何", "为什么", "為什麼", "为啥", "哪", "吗", "嗎", "什么", "什麼", "能否", "可以", "求", "帮", "幫", "救",
		// English
		"upload", "download", "module", "script", "certificate", "bind", "link", "login", "log in", "sign", "register", "password", "verif", "mail",
		"grant", "permission", "authori", "bot", "account", "avatar", "query", "data", "game", "server", "transfer", "sponsor", "pay", "refund",
		"error", "fail", "wrong", "bug", "crash", "broken", "issue", "problem", "timeout", "denied", "invalid", "missing", "lost", "not ", "n't", "cannot",
		"ban", "appeal", "delete", "remove", "hack", "stolen", "security", "report", "suggest", "feature", "add ", "please", "help", "how", "why", "what", "where",
		"qq", "suite", "mysekai", "token", "oauth", "api", "ios", "android", "iphone", "ipad", "loon", "surge", "shadowrocket", "quantumult", "stash",
		// Japanese and Korean
		"アップロード", "ログイン", "パスワード", "アカウント", "ボット", "データ", "エラー", "連携", "認証", "失敗", "できな", "出来な", "助け", "方法", "どう", "削除", "引き継",
		"업로드", "로그인", "비밀번호", "계정", "봇", "데이터", "오류", "에러", "연동", "인증", "실패", "안 ", "안돼", "못", "도와", "어떻게", "삭제",
	}
	// negation is a complaint about something, apart from "I do not know" alone.
	negation = regexp.MustCompile(`[不没沒][^会會知懂\s]`)
)

// saysNothing reports whether subject and message, taken together, contain nothing
// that anybody could act on. A ticket is only closed when the model thinks so as
// well.
func saysNothing(subject, message string) bool {
	text := strings.ToLower(cleanText(subject + "\n" + message))
	letters := 0
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			letters++
		}
	}
	if letters >= minLetters || errorCode.MatchString(text) || negation.MatchString(text) {
		return false
	}
	for _, run := range digitRun.FindAllString(text, -1) {
		if countDigits(run) >= minGameIDDigits {
			return false
		}
	}
	for _, word := range problemWords {
		if strings.Contains(text, word) {
			return false
		}
	}
	return true
}

// cleanText returns text without the characters that only hide or reorder others,
// and in NFKC, where full width letters and digits are the ordinary ones.
func cleanText(text string) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r' || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r):
			return '\n'
		case unprintable(r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, ""))
	return norm.NFKC.String(text)
}

// nearlySame reports whether two tickets say the same, apart from punctuation,
// spaces and a few characters. Different numbers make different tickets: the same
// text about another game account is no repetition.
func nearlySame(a, b string) bool {
	x, y := lettersOf(a), lettersOf(b)
	if string(x) == string(y) {
		return true
	}
	if string(digitsOf(x)) != string(digitsOf(y)) {
		return false
	}
	return bigramSimilarity(x, y) >= minSimilarity
}

const minSimilarity = 0.9

func lettersOf(text string) []rune {
	return []rune(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return r
		}
		return -1
	}, strings.ToLower(cleanText(text))))
}

func digitsOf(text []rune) []rune {
	var digits []rune
	for _, r := range text {
		if unicode.IsNumber(r) {
			digits = append(digits, r)
		}
	}
	return digits
}

// bigramSimilarity is the share of the pairs of neighbouring characters that two
// texts have in common (Sørensen–Dice), from 0 to 1.
func bigramSimilarity(a, b []rune) float64 {
	if len(a) < 2 || len(b) < 2 {
		return 0
	}
	pairs := make(map[[2]rune]int, len(a))
	for i := range len(a) - 1 {
		pairs[[2]rune{a[i], a[i+1]}]++
	}
	common := 0
	for i := range len(b) - 1 {
		if pair := [2]rune{b[i], b[i+1]}; pairs[pair] > 0 {
			pairs[pair]--
			common++
		}
	}
	return 2 * float64(common) / float64(len(a)+len(b)-2)
}
