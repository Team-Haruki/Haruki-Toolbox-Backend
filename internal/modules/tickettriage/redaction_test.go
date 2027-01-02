package tickettriage

import (
	"strings"
	"testing"
)

func TestRedactText(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"mail address", "邮箱是someone.else+a@example.com，收不到", "邮箱是[email],收不到"},
		{"mail address in full width", "ｓｏｍｅｏｎｅ＠ｅｘａｍｐｌｅ．ｃｏｍ 收不到", "[email] 收不到"},
		{"mail address with spaces", "someone @ example . com", "[email]"},
		{"mail address in words", "someone(at)example(dot)com", "[email]"},
		{"mail address hidden by invisible characters", "some\u200bone@exa\u2060mple.com", "[email]"},
		{"two mail addresses", "a@b.cn和c@d.cn", "[email]和[email]"},
		{"numeric mail address", "1234567890@example.com", "[email]"},

		{"link", "看这里https://example.com/a?b=c#d，打不开", "看这里[link]打不开"},
		{"link without scheme", "example.com/a/b 打不开", "[link] 打不开"},
		{"www", "www.example.test打不开", "[link]打不开"},
		{"bare domain", "在 sub.example.com 上传", "在 [link] 上传"},
		{"other scheme", "shadowrocket://install?module=abc 没反应", "[link] 没反应"},
		{"link with credentials", "http://user:pw@example.com/x", "[link]"},
		{"link in full width", "ｈｔｔｐｓ：／／ｅｘａｍｐｌｅ．ｃｏｍ／ａ", "[link]"},

		{"six digits", "号码123456不行", "号码[number]不行"},
		{"five digits", "错误10005不行", "错误10005不行"},
		{"QQ", "QQ1234567890", "QQ[number]"},
		{"game ID", "ID：123456789012345678", "ID:[long number]"},
		{"full width digits", "１２３４５６７８９０", "[number]"},
		{"digits with spaces", "1 2 3 4 5 6 7 8", "[number]"},
		{"digits with separators", "138-0013-8000", "[number]"},
		{"digits with dots and commas", "123,456.789", "[number]"},
		{"digits with full width separators", "１２３－４５６－７８９", "[number]"},
		{"circled digits", "①②③④⑤⑥⑦", "[number]"},
		{"arabic digits", "٠١٢٣٤٥٦٧", "[number]"},
		{"digits hidden by invisible characters", "123\u200b456\u200d789", "[number]"},
		{"address of a computer", "连不上 10.1.2.3", "连不上 [number]"},
		{"telephone number", "+81 (90) 1234 5678", "+[long number]"},

		{"date", "2027-01-02 开始", "[date] 开始"},
		{"date and time", "2027/1/2 12:30", "[date]"},
		{"two short numbers", "试了 3 次，等了 10 分钟", "试了 3 次,等了 10 分钟"},

		{"password", "我的密码是abc123", "我的密码是[secret]"},
		{"password with colon", "password: hunter", "password: [secret]"},
		{"password of letters", "密码：correct", "密码:[secret]"},
		{"password of digits", "密码 1234", "密码 [secret]"},
		{"token", "token=short", "token=[secret]"},
		{"verification code", "验证码是 4711", "验证码是 [secret]"},
		{"transfer code", "引继码 Ab3dEf6hIj9kLm", "引继码 [secret]"},
		{"transfer code in Japanese", "引き継ぎコードは Ab3dEf6h です", "引き継ぎコードは [secret] です"},
		{"transfer code alone", "Ab3dEf6hIj9kLmNo 这个不行", "[secret] 这个不行"},
		{"transfer code of letters", "aBcDeFgHiJkLmNoP", "[secret]"},
		{"transfer code in full width", "Ａｂ３ｄＥｆ６ｈＩｊ９ｋ", "[secret]"},
		{"transfer code in groups", "code: ab12-cd34-ef56", "code: [secret]"},
		{"grouped password", "密码:ab12 cd34 ef56", "密码:[secret]"},
		{"JWT", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhIn0.c2lnbmF0dXJl", "[secret]"},
		{"UUID", "3f2504e0-4f89-41d3-9a0c-0305e82c3301", "[secret]"},
		{"hash", "e3b0c44298fc1c149afbf4c8996fb924", "[secret]"},
		{"bearer", "Authorization: Bearer abcdef0123456789", "Authorization: Bearer [secret]"},

		{"password in brackets", "password (abc123)", "password ([secret]"},
		{"password in square brackets", "密码是[abc123]", "密码是[secret]"},
		{"password on the next line", "密码\nabc123", "密码\n[secret]"},
		{"password before its name", "abc123是我的密码，登录不了", "[secret]是我的密码,登录不了"},
		{"sentence after the password", "密码:abc123，登录不了", "密码:[secret]登录不了"},

		{"forgotten password", "忘记密码了怎么办", "忘记密码了怎么办"},
		{"password in a sentence", "My password is wrong and password reset fails", "My password is wrong and password reset fails"},
		{"password at the end", "I forgot my password. Please help", "I forgot my password. Please help"},
		{"changing the password", "How do I change password?", "How do I change password?"},
		{"error code", "HTTP 404 和 E1002", "HTTP 404 和 E1002"},
		{"device", "iPhone15 iOS18.1 用 Shadowrocket 上传MySekai失败", "iPhone15 iOS18.1 用 Shadowrocket 上传MySekai失败"},
		{"plain English", "The authorization page shows nothing", "The authorization page shows nothing"},
		{"plain Chinese", "怎么授权给机器人？", "怎么授权给机器人?"},
		{"nothing", "", ""},
	} {
		got := redactText(tc.text)
		if got != tc.want {
			t.Errorf("%s: %q became %q, want %q", tc.name, tc.text, got, tc.want)
		}
		if again := redactText(got); again != got {
			t.Errorf("%s: a second time %q became %q", tc.name, got, again)
		}
	}
}

// Whatever surrounds them, these must not survive.
func TestRedactTextInEverySurrounding(t *testing.T) {
	for _, secret := range []string{"someone@example.com", "https://example.com/abc", "1234567890123456", "123456", "Ab3dEf6hIj9kLmNo"} {
		for _, around := range [][2]string{
			{"", ""}, {"我的", "不行"}, {"(", ")"}, {"「", "」"}, {"\"", "\""}, {":", ","}, {"：", "，"}, {"\n", "\n"}, {"\u202e", "\u202c"}, {"[", "]"}, {"a ", " b"}, {"**", "**"}, {"`", "`"},
		} {
			text := around[0] + secret + around[1]
			if got := redactText(text); strings.Contains(got, secret) || !strings.Contains(got, "[") {
				t.Errorf("%q became %q", text, got)
			}
		}
	}
}
