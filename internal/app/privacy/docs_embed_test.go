package privacy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestEmbeddedRevisionFourteenDocuments(t *testing.T) {
	for _, doc := range []struct {
		name  string
		title string
		text  string
	}{
		{"privacy", "# TokenScope 隐私政策", PolicyMarkdown()},
		{"terms", "# TokenScope 最终用户许可与免责协议", TermsMarkdown()},
	} {
		t.Run(doc.name, func(t *testing.T) {
			canonical, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "docs", doc.name+".md"))
			if err != nil {
				t.Fatal(err)
			}
			if !utf8.Valid(canonical) || doc.text != string(canonical) {
				t.Fatal("嵌入正文必须与仓库 docs 下的原始 UTF-8 字节一致")
			}
			lines := strings.Split(doc.text, "\n")
			if len(lines) < 5 || strings.TrimSpace(lines[0]) != doc.title ||
				!strings.HasPrefix(lines[2], "更新日期：") ||
				!strings.HasPrefix(lines[3], "生效日期：") ||
				!strings.HasPrefix(lines[4], "适用范围：") ||
				!strings.Contains(lines[4], "共同同意修订号：14") {
				t.Fatalf("共同同意修订 14 文档标题或头信息不完整")
			}
			for _, requirement := range []string{
				"原生 GPU", "不依赖 WebView2 运行时", "同意修订 14 后",
				"一次性只读迁移", "主题", "四桶配色", "筛选偏好", "tokenscope-tz",
				"~/.tokenscope/settings.toml", "不修改或删除旧目录", "不读取其他应用",
				"价格同步代理", "修订 1–13", "勾选", "「下一步」", "静默安装", "旧版 Antigravity IDE", "1.16.5", "安装", "conversations", "默认关闭", "单独授权",
				"Xiaomi MiMo", "mimocode.db", "MIMOCODE_DB", "工作目录", "Max Mode", "DeepSeek Harness", "DSH_HOME", "CodeBuddy CLI", "主会话", "子代理", "明确同意", "ZCode", "model_usage", "WAL",
				"OpenCode", "opencode.db", "OPENCODE_DB", "思考等级",
				"Qoder", "Qoder CN", ".qoder/projects", ".qoder-cn/projects", "state.json", "qoder-worker-runtime",
			} {
				if !strings.Contains(doc.text, requirement) {
					t.Errorf("缺少修订 14 披露 %q", requirement)
				}
			}
			for _, obsolete := range []string{
				"基于微软 WebView2", "Microsoft WebView2", "共同同意修订号：11", "同意并继续安装", "运行协议窗口",
			} {
				if strings.Contains(doc.text, obsolete) {
					t.Errorf("残留过时表述 %q", obsolete)
				}
			}
		})
	}
}
