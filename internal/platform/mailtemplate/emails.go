package mailtemplate

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// This file holds the content of every email the backend sends. Each
// constructor returns data only; the shared layout draws it.

const ignoreIfNotYou = "如果这不是您本人的操作，请忽略此邮件，您的账号不会发生任何变化。请勿将验证码告诉任何人。"

// codeNote states a code's lifetime in whole minutes, rounded down so the
// mail never promises more time than the code has.
func codeNote(ttl time.Duration) string {
	if minutes := int(ttl / time.Minute); minutes >= 1 {
		return fmt.Sprintf("%d 分钟内有效", minutes)
	}
	return "1 分钟内有效"
}

// EmailVerificationCode is the one-time code that proves the recipient owns
// an email address (used when binding a QQ account).
func EmailVerificationCode(code string, ttl time.Duration) Email {
	return Email{
		Subject:   subject("邮箱验证码"),
		Preheader: "您的邮箱验证码，" + codeNote(ttl) + "。",
		Title:     "验证您的邮箱",
		Intro:     []string{"您正在 Haruki 工具箱中验证此邮箱地址。请在页面中输入下方验证码完成验证。"},
		Code:      &Code{Label: "验证码", Value: code, Note: codeNote(ttl)},
		Notice:    ignoreIfNotYou,
	}
}

// BotVerificationCode is the one-time code for registering a HarukiBot NEO
// account or resetting its credential.
func BotVerificationCode(code string, ttl time.Duration) Email {
	return Email{
		Subject:   subject("HarukiBot NEO 验证码"),
		Preheader: "HarukiBot NEO 验证码，" + codeNote(ttl) + "。",
		Title:     "验证您的 QQ 邮箱",
		Intro:     []string{"您正在 Haruki 工具箱中注册 HarukiBot NEO 或重置其凭据。请在页面中输入下方验证码继续。"},
		Code:      &Code{Label: "验证码", Value: code, Note: codeNote(ttl)},
		Notice:    ignoreIfNotYou,
	}
}

// BotCredentialReset tells the owner of a QQ that the credential of their
// HarukiBot NEO was replaced. It never carries the credential.
func BotCredentialReset(botID string, at time.Time) Email {
	return Email{
		Subject: subject("HarukiBot NEO 凭据已重置"),
		Title:   "HarukiBot NEO 凭据已重置",
		Intro: []string{
			"您的 HarukiBot NEO 刚刚通过寄到此邮箱的验证码换了新的凭据，原来的凭据已失效。仍在使用原凭据的 Bot 需要换上新凭据才能继续连接。",
		},
		Details: nonEmptyDetails(
			Detail{Label: "Bot ID", Value: strings.TrimSpace(botID)},
			Detail{Label: "时间", Value: FormatTime(at)},
		),
		Notice: "如果这不是您本人的操作，请立即在 Haruki 工具箱中再次重置凭据，使刚刚签发的凭据失效，并联系管理员。请勿将验证码告诉任何人。",
	}
}

// AccountRecovery carries everything a recovery needs. The code only works on
// the page behind link, so the two belong together and to this mailbox.
func AccountRecovery(code, link string, ttl time.Duration) Email {
	return Email{
		Subject:   subject("找回账号"),
		Preheader: "找回账号的链接和验证码，" + codeNote(ttl) + "。",
		Title:     "找回您的账号",
		Intro:     []string{"我们收到了找回 Haruki 工具箱账号的请求。请点击下方按钮打开找回页面，并在该页面输入验证码，之后即可设置新密码。"},
		Code:      &Code{Label: "验证码", Value: code, Note: codeNote(ttl)},
		Action:    &Action{Label: "打开找回页面", URL: link},
		Outro:     []string{"验证码只能在此链接打开的页面中使用。"},
		Notice:    "如果这不是您本人的操作，请忽略此邮件，您的密码不会改变。请勿将此邮件或其中的验证码告诉任何人。",
	}
}

// AccountRecoveredAnew follows a recovery that removed every earlier way to
// sign in, because nobody had confirmed the address before.
func AccountRecoveredAnew(at time.Time) Email {
	return Email{
		Subject: subject("账号已找回"),
		Title:   "您的账号已找回",
		Intro: []string{
			"此邮箱以前没有验证过，所以找回时移除了账号原有的全部登录方式（密码、通行密钥、两步验证和已关联的登录方式），并退出了所有设备。",
			"请在设置页面设置新密码，或添加其他登录方式。",
		},
		Details: []Detail{{Label: "时间", Value: FormatTime(at)}},
		Notice:  "如果这不是您本人的操作，请重新找回账号，并联系管理员。",
	}
}

// GameAccountTransferred tells the previous owner that a game account
// binding moved to another Toolbox account after an in-game ownership check.
func GameAccountTransferred(server, gameUserID string, at time.Time) Email {
	return Email{
		Subject: subject("游戏账号绑定已转移"),
		Title:   "游戏账号绑定已转移",
		Intro: []string{
			"您在 Haruki 工具箱绑定的一个游戏账号，已通过游戏内归属验证转移到另一个工具箱账号。您的工具箱账号不再绑定该游戏账号。",
		},
		Details: []Detail{
			{Label: "服务器", Value: strings.ToUpper(strings.TrimSpace(server))},
			{Label: "游戏账号 ID", Value: strings.TrimSpace(gameUserID)},
			{Label: "时间", Value: FormatTime(at)},
		},
		Notice: "如果这不是您预期的变更，请尽快检查该游戏账号的安全状况（例如在游戏内重新生成引继码），并通过工单联系管理员。",
	}
}

// GameAccountMovedByAdmin tells the previous owner that an administrator moved
// a game account binding to another Toolbox account.
func GameAccountMovedByAdmin(server, gameUserID string, at time.Time) Email {
	return Email{
		Subject: subject("游戏账号绑定已由管理员转移"),
		Title:   "游戏账号绑定已由管理员转移",
		Intro: []string{
			"管理员已将您在 Haruki 工具箱绑定的一个游戏账号转移到另一个工具箱账号。您的工具箱账号不再绑定该游戏账号，您为它设置的数据公开与分享也已关闭。",
		},
		Details: []Detail{
			{Label: "服务器", Value: strings.ToUpper(strings.TrimSpace(server))},
			{Label: "游戏账号 ID", Value: strings.TrimSpace(gameUserID)},
			{Label: "时间", Value: FormatTime(at)},
		},
		Notice: "如果您没有提出过这项申请，或认为转移有误，请通过工单联系管理员。",
	}
}

// AccountEmailChangedByAdmin goes to the address an account used before an
// administrator changed it. It does not name the new address: whoever reads
// this mailbox may no longer be the account's owner.
func AccountEmailChangedByAdmin(at time.Time) Email {
	return Email{
		Subject: subject("账号邮箱已由管理员更改"),
		Title:   "账号邮箱已由管理员更改",
		Intro: []string{
			"管理员已更改您的 Haruki 工具箱账号邮箱。此邮箱不再用于密码登录或找回该账号；已关联的第三方登录和通行密钥不受影响。",
		},
		Details: []Detail{{Label: "时间", Value: FormatTime(at)}},
		Notice:  "如果您没有提出过这项申请，请尽快联系管理员。",
	}
}

// noMoreChangeMails is in the last mail about changes for an hour.
const noMoreChangeMails = "一小时内的后续更改不再逐一发送邮件，请到账号设置中核对。"

// AccountEmailChanged goes to the address an account had before its owner, or
// somebody with a session of theirs, set another one. last says that no further
// mails follow for now.
func AccountEmailChanged(at time.Time, last bool) Email {
	return accountChanged(last, Email{
		Subject: subject("账号邮箱已更改"),
		Title:   "您的账号邮箱已更改",
		Intro: []string{
			"您的 Haruki 工具箱账号已改用另一个邮箱。此邮箱不再用于登录或找回该账号，除了进行更改的那台设备，其他设备都会退出登录。",
		},
		Details: []Detail{{Label: "时间", Value: FormatTime(at)}},
		Notice:  "如果这不是您本人的操作，请立即联系管理员。请勿将密码或验证码告诉任何人。",
	})
}

// AccountSignInMethodChanged follows a new, changed or removed way to sign in.
// method names it.
func AccountSignInMethodChanged(method string, at time.Time, last bool) Email {
	return accountChanged(last, Email{
		Subject: subject("账号的登录方式已更改"),
		Title:   "您的登录方式已更改",
		Intro:   []string{"您的 Haruki 工具箱账号刚刚添加、更改或移除了下面这种登录方式。"},
		Details: []Detail{{Label: "登录方式", Value: method}, {Label: "时间", Value: FormatTime(at)}},
		Notice:  "如果这不是您本人的操作，请立即打开工具箱，在账号设置中更改密码，并移除您不认识的登录方式。如果已经无法登录，请找回账号或联系管理员。",
	})
}

// ConnectionDetails says who was connected and what they can see. QQ is empty
// for the user of a bot, whose name is then BotName. App is the name of the app
// of that bot unless it is QQ.
type ConnectionDetails struct {
	QQ, App, BotName string
	AllAccounts      bool
	Accounts         int
	DataTypes        []string
}

// ConnectionAdded follows a new connection, or one that may see more than
// before. It says how to end it, which a new password does not do.
func ConnectionAdded(d ConnectionDetails, at time.Time, last bool) Email {
	who := "QQ " + d.QQ
	if d.QQ == "" {
		who = "QQ 官方机器人"
		if d.App != "" {
			who = d.App + " 机器人"
		}
		if name := strings.TrimSpace(d.BotName); name != "" {
			who += "「" + name + "」"
		}
	}
	accounts := "全部游戏账号，包括以后绑定的"
	if !d.AllAccounts {
		accounts = fmt.Sprintf("选中的 %d 个游戏账号", d.Accounts)
	}
	names := map[string]string{"suite": "Suite", "mysekai": "MySekai"}
	var kinds []string
	for _, kind := range d.DataTypes {
		if name := names[kind]; name != "" {
			kinds = append(kinds, name)
		}
	}
	return accountChanged(last, Email{
		Subject: subject("新的数据连接"),
		Title:   "有新的连接可以查看您的数据",
		Intro:   []string{"您的 Haruki 工具箱账号刚刚允许下面的聊天身份通过 HarukiBot 查看游戏数据，或扩大了它可以查看的范围。"},
		Details: nonEmptyDetails(
			Detail{Label: "连接", Value: who},
			Detail{Label: "游戏账号", Value: accounts},
			Detail{Label: "数据", Value: strings.Join(kinds, "、")},
			Detail{Label: "时间", Value: FormatTime(at)},
		),
		Notice: "如果这不是您本人的操作，请立即打开工具箱，在「HarukiBot 数据授权」中取消这个连接，并更改密码。只更改密码不会取消连接。",
	})
}

func accountChanged(last bool, email Email) Email {
	if last {
		email.Outro = []string{noMoreChangeMails}
	}
	return email
}

// InheritVaultActivity describes one access to a stored transfer code. It
// never carries the code, its password or any credential.
type InheritVaultActivity struct {
	Server           string
	MaskedGameUserID string
	IP               string
	At               time.Time
}

// details leaves out any value that is unknown, so a security notice is
// never dropped for lack of an optional field.
func (a InheritVaultActivity) details(action string) []Detail {
	return nonEmptyDetails(
		Detail{Label: "操作", Value: action},
		Detail{Label: "服务器", Value: strings.ToUpper(strings.TrimSpace(a.Server))},
		Detail{Label: "游戏账号", Value: strings.TrimSpace(a.MaskedGameUserID)},
		Detail{Label: "时间", Value: FormatTime(a.At)},
		Detail{Label: "IP 地址", Value: strings.TrimSpace(a.IP)},
	)
}

func nonEmptyDetails(all ...Detail) []Detail {
	var details []Detail
	for _, d := range all {
		if d.Value != "" {
			details = append(details, d)
		}
	}
	return details
}

const inheritNotYou = "如果这不是您本人的操作，请立即修改 Haruki 工具箱密码（如设置了保险库 PIN，请一并更换），在保险库中销毁该条目，并在游戏内重新生成引继码，使原引继码失效。"

// InheritCodeRevealed tells the owner that a transfer code stored in their
// inherit vault was shown.
func InheritCodeRevealed(a InheritVaultActivity) Email {
	return Email{
		Subject: subject("保险库中的引继码已被查看"),
		Title:   "引继码已被查看",
		Intro:   []string{"您的 Haruki 工具箱引继码保险库中，有一条引继码刚刚被查看。"},
		Details: a.details("查看引继码"),
		Notice:  inheritNotYou,
	}
}

// InheritCodeReissued tells the owner that a new transfer code was issued
// from their inherit vault, which invalidates the previous one.
func InheritCodeReissued(a InheritVaultActivity) Email {
	return Email{
		Subject: subject("保险库中的引继码已重新签发"),
		Title:   "引继码已重新签发",
		Intro: []string{
			"您的 Haruki 工具箱引继码保险库刚刚为一个游戏账号签发了新的引继码，原引继码已失效。新引继码只能在保险库中查看。",
		},
		Details: a.details("重新签发引继码"),
		Notice:  inheritNotYou,
	}
}

// InheritVaultKeyChange describes a change of the key of an inherit vault. It
// names what opens the vault, never the secret itself.
type InheritVaultKeyChange struct {
	// PIN says that a vault PIN opens the key, not the Toolbox password.
	PIN bool
	IP  string
	At  time.Time
}

func (c InheritVaultKeyChange) details(action string) []Detail {
	return nonEmptyDetails(
		Detail{Label: "操作", Value: action},
		Detail{Label: "时间", Value: FormatTime(c.At)},
		Detail{Label: "IP 地址", Value: strings.TrimSpace(c.IP)},
	)
}

const (
	inheritKeyNotYou   = "如果这不是您本人的操作，请立即修改 Haruki 工具箱密码并退出其他设备，然后重置保险库（其中的条目会全部删除），并在游戏内重新生成引继码，使原引继码失效。"
	inheritResetNotYou = "如果这不是您本人的操作，请立即修改 Haruki 工具箱密码并退出其他设备。"
)

// InheritVaultKeyCreated tells the owner that their inherit vault has a key
// from now on, and what opens it.
func InheritVaultKeyCreated(c InheritVaultKeyChange) Email {
	opens := "您的 Haruki 工具箱密码"
	if c.PIN {
		opens = "刚刚设置的保险库 PIN"
	}
	return Email{
		Subject: subject("引继码保险库已启用"),
		Title:   "引继码保险库已启用",
		Intro:   []string{"您的 Haruki 工具箱引继码保险库刚刚建立了密钥。以后查看或重新签发保险库中的引继码，需要输入" + opens + "。"},
		Details: c.details("建立保险库密钥"),
		Notice:  inheritKeyNotYou,
	}
}

// InheritVaultKeyMovedToPIN tells the owner that a PIN opens their inherit
// vault from now on instead of the Toolbox password.
func InheritVaultKeyMovedToPIN(c InheritVaultKeyChange) Email {
	return Email{
		Subject: subject("引继码保险库已改用 PIN"),
		Title:   "引继码保险库已改用 PIN",
		Intro:   []string{"您的 Haruki 工具箱引继码保险库刚刚改用保险库 PIN。以后查看或重新签发保险库中的引继码，需要输入这个 PIN，不再使用工具箱密码。"},
		Details: c.details("改用保险库 PIN"),
		Notice:  inheritKeyNotYou,
	}
}

// InheritVaultReset tells the owner that the key of their inherit vault and
// every entry in it are gone.
func InheritVaultReset(c InheritVaultKeyChange, destroyedEntries int) Email {
	return Email{
		Subject: subject("引继码保险库已重置"),
		Title:   "引继码保险库已重置",
		Intro:   []string{fmt.Sprintf("您的 Haruki 工具箱引继码保险库刚刚被重置，密钥和其中的 %d 个条目已删除，无法恢复。下次引继时会重新建立密钥。", destroyedEntries)},
		Details: c.details("重置保险库"),
		Notice:  inheritResetNotYou,
	}
}

// TicketEvent is what happened on a ticket.
type TicketEvent int

const (
	// TicketCreated goes to administrators.
	TicketCreated TicketEvent = iota
	// TicketUserReplied goes to administrators.
	TicketUserReplied
	// TicketAdminReplied goes to the ticket creator.
	TicketAdminReplied
)

// Ticket is the content of a ticket notification.
type Ticket struct {
	Event    TicketEvent
	PublicID string
	Subject  string
	Status   string
	Preview  string
	URL      string
}

const (
	ticketSubjectMaxRunes = 60
	ticketPreviewMaxRunes = 1000
)

// TicketNotification announces new ticket activity. Ticket subjects and
// messages are user input; the layout escapes them.
func TicketNotification(t Ticket) Email {
	headline, title, intro := "工单通知", "工单有新动态", "工单有新的动态。"
	switch t.Event {
	case TicketCreated:
		headline, title, intro = "新工单", "收到新工单", "有用户提交了新工单。"
	case TicketUserReplied:
		headline, title, intro = "用户回复", "工单有用户回复", "用户在工单中发表了新回复。"
	case TicketAdminReplied:
		headline, title, intro = "工单有新回复", "您的工单有新回复", "管理员回复了您的工单。"
	}

	publicID := strings.TrimSpace(t.PublicID)
	ticketSubject := strings.TrimSpace(t.Subject)
	line := headline
	if ref := strings.TrimSpace(publicID + " " + truncateRunes(ticketSubject, ticketSubjectMaxRunes)); ref != "" {
		line += "：" + ref
	}

	e := Email{
		Subject: subject(line),
		Title:   title,
		Intro:   []string{intro},
		Details: nonEmptyDetails(
			Detail{Label: "工单编号", Value: publicID},
			Detail{Label: "主题", Value: ticketSubject},
			Detail{Label: "状态", Value: strings.TrimSpace(t.Status)},
		),
	}
	if preview := strings.TrimSpace(t.Preview); preview != "" {
		e.Quote = &Quote{Label: "内容摘要", Text: truncateRunes(preview, ticketPreviewMaxRunes)}
	}
	// A misconfigured frontend URL costs the button, not the notification.
	if url := strings.TrimSpace(t.URL); isWebURL(url) {
		e.Action = &Action{Label: "查看工单", URL: url}
	}
	return e
}

func truncateRunes(value string, maxRunes int) string {
	if utf8.RuneCountInString(value) <= maxRunes {
		return value
	}
	runes := []rune(value)
	return string(runes[:maxRunes-1]) + "…"
}
