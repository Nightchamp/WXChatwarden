package cw

import (
	"strings"
	"testing"
)

func TestImageRequestLike(t *testing.T) {
	yes := []string{
		"生成，可惜你不在海边，吃不到这碗演示汤面",
		"@演示机器人 生成：一只戴帽子的猫",
		"@演示 机器人 生成，一碗演示汤面",
		"＠演示机器人 ＠另一位 画：一棵树",
		"帮我画一张春天的海报",
		"把这张图片改成黑白的",
		"照片背景换成蓝色",
		"能不能出图",
		"再做一个头像",
		"这张图P掉路人",
	}
	no := []string{
		"今天天气不错",
		"这张图片是哪里拍的",
		"生成式模型是怎么训练的",
		"这个头像挺好看",
		"照片是 JPG 吗",
		"来看这张图",
		"帮我总结一下\n  ↳ 回复 演示成员: 生成图片：一只猫",
		"@演示机器人 ",
		"",
	}
	for _, s := range yes {
		if !imageRequestLike(s) {
			t.Errorf("imageRequestLike(%q) = false, want true", s)
		}
	}
	for _, s := range no {
		if imageRequestLike(s) {
			t.Errorf("imageRequestLike(%q) = true, want false", s)
		}
	}
}

func TestImageGenHowToHint(t *testing.T) {
	if imageGenEnabled() {
		hint := imageGenHowToHint("生成，一碗演示汤面")
		if !strings.Contains(hint, "生成图片：") || !strings.Contains(hint, "引用那张图") {
			t.Fatalf("hint does not say how to ask: %q", hint)
		}
		if n := imageGenRouteNotice(); !strings.Contains(n, "生成图片：") || isImageGenMarker(n) || isInternalImageGenMarkerLike(n) {
			t.Fatalf("route notice is not a plain how-to: %q", n)
		}
	}
	if imageGenHowToHint("今天天气不错") != "" {
		t.Fatal("hint offered for ordinary chat")
	}
}
