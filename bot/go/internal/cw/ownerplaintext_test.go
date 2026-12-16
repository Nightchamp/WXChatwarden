package cw

import (
	"strings"
	"testing"
)

func TestOwnerPlainText(t *testing.T) {
	in := "## 结论\n\n" +
		"**可以直接用。** 详见 [示例文档](https://example.com/docs) 和 <https://example.com>。\n\n" +
		"1. **第一步**：运行 `demo --check`\n" +
		"   - 子项 ~~旧说法~~ 新说法\n" +
		"* 星号列表\n" +
		"> 引用一行\n" +
		"---\n" +
		"| 名称 | 价格 |\n" +
		"|:---|---:|\n" +
		"| 套餐A | **10** 元 |\n" +
		"\n\n\n" +
		"```yaml\n" +
		"- key: **原样**\n" +
		"# 注释\n" +
		"```\n" +
		"#123 不是标题，a*b*c 保留，__init__ 保留"
	want := "结论\n\n" +
		"可以直接用。 详见 示例文档（https://example.com/docs） 和 https://example.com。\n\n" +
		"1. 第一步：运行 demo --check\n" +
		"   • 子项 旧说法 新说法\n" +
		"• 星号列表\n" +
		"引用一行\n" +
		"名称 / 价格\n" +
		"套餐A / 10 元\n\n" +
		"- key: **原样**\n" +
		"# 注释\n" +
		"#123 不是标题，a*b*c 保留，__init__ 保留"
	if got := ownerPlainText(in); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestOwnerReportTextFlag(t *testing.T) {
	in := "**加粗** 和 `代码`"
	t.Setenv("CW_V3219_OWNER_PLAINTEXT", "0")
	if got := ownerReportText(in); got != in {
		t.Fatalf("off: %q", got)
	}
	t.Setenv("CW_V3219_OWNER_PLAINTEXT", "1")
	if got := ownerReportText(in); got != "加粗 和 代码" {
		t.Fatalf("on: %q", got)
	}
}

func TestOjFinishTextsPlain(t *testing.T) {
	t.Setenv("CW_V3219_OWNER_PLAINTEXT", "1")
	got := ojFailureText("owner-abcdef123456", map[string]any{"error": "cancelled", "partial": "### 进展\n- **已完成** 第一步"})
	want := "管理员任务 #123456 已按你的指令停止。\n停止前的进展：\n进展\n• 已完成 第一步\n停止前的操作可能已经生效，未自动重试。"
	if got != want {
		t.Fatalf("got %q", got)
	}
}

func TestOwnerPlainTextEdges(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"power", "算一下 2**10 + 3**4", "算一下 2**10 + 3**4"},
		{"power in code", "用 `2**10` 计算", "用 2**10 计算"},
		{"glob", "匹配 src/**/test/** 下的文件", "匹配 src/**/test/** 下的文件"},
		{"bold in code kept", "运行 `echo **x**` 即可", "运行 echo **x** 即可"},
		{"bold cjk", "结论：**可以**用", "结论：可以用"},
		{"paren link", "[Go](https://example.com/wiki/Go_(lang)) 页面", "Go（https://example.com/wiki/Go_(lang)） 页面"},
		{"bare table", "名称 | 状态\n--- | ---\n示例 | 就绪\n\n之后", "名称 / 状态\n示例 / 就绪\n\n之后"},
		{"escaped pipe", "| 写法 | 说明 |\n|---|---|\n| A \\| B | 或 |", "写法 / 说明\nA | B / 或"},
		{"long fence", "````md\n```sh\n- item\n```\n````\n- 外面", "```sh\n- item\n```\n• 外面"},
		{"tilde fence", "~~~\n```\n# 不是标题\n~~~", "```\n# 不是标题"},
		{"blank lines in code", "```\na\n\n\n\nb\n```\n\n\n\n后面", "a\n\n\n\nb\n\n后面"},
		{"code header row", "`a\\|b` | 值\n---|---\nx | y", "a|b / 值\nx / y"},
		{"indented fence", "1. 检查配置\n    ```yaml\n    - api\n    ```\n2. 重启", "1. 检查配置\n    - api\n2. 重启"},
		{"pipe in code cell", "| 命令 | 用途 |\n|---|---|\n| `journalctl -u demo | tail -n 20` | 看日志 |", "命令 / 用途\njournalctl -u demo | tail -n 20 / 看日志"},
		{"bold around code", "**运行 `go test` 确认状态**", "运行 go test 确认状态"},
		{"list item fence", "- ```yaml\n  - enabled: true\n  ```\n## 下一节", "  - enabled: true\n下一节"},
		{"quoted fence", "> ```yaml\n> - enabled: true\n> ```\n**完**", "- enabled: true\n完"},
		{"double backtick literal", "围栏写成 `` ```sh `` 即可", "围栏写成 ```sh 即可"},
		{"nested fence in yaml", "```yaml\nguide: |\n  ```md\n  - Keep backups\n  ```\n  - Keep logs\n```\n- 外面", "guide: |\n  ```md\n  - Keep backups\n  ```\n  - Keep logs\n• 外面"},
		{"quoted redirection", "> ```sh\n> > \"$log\"\n> ```", "> \"$log\""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ownerPlainText(c.in); got != c.want {
				t.Fatalf("got:\n%q\nwant:\n%q", got, c.want)
			}
		})
	}
}

func TestOwnerReportTextFallbacks(t *testing.T) {
	t.Setenv("CW_V3219_OWNER_PLAINTEXT", "1")
	in := "字段 `\"toolAction\"`: 示例"
	if got := ownerReportText(in); got != in {
		t.Fatalf("protocol-looking result must fall back to raw: %q", got)
	}
	got := ojFailureText("owner-abcdef123456", map[string]any{"error": "cancelled", "partial": "```sh"})
	if strings.Contains(got, "停止前的进展") {
		t.Fatalf("empty converted partial must be dropped: %q", got)
	}
}

func TestOjPartialTailKeepsIndent(t *testing.T) {
	t.Setenv("CW_V3219_OWNER_PLAINTEXT", "1")
	got := ojPartialTail("\n```yaml\n  a: 1\n  b: 2\n```\n")
	if got != "  a: 1\n  b: 2" {
		t.Fatalf("got %q", got)
	}
	t.Setenv("CW_V3219_OWNER_PLAINTEXT", "0")
	if got := ojPartialTail("  x  \n"); got != "x" {
		t.Fatalf("off: %q", got)
	}
}
