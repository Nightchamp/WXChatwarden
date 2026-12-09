package cw

import (
	"strings"
	"testing"
)

func TestImageRequestLike(t *testing.T) {
	yes := []string{
		"生成，可惜你不在海边，吃不到这碗演示汤面",
		"@演示机器人 生成：一只戴帽子的猫",
		"帮我画一张春天的海报",
		"把这张图片改成黑白的",
		"照片背景换成蓝色",
		"能不能出图",
		"再做一个头像",
	}
	no := []string{
		"今天天气不错",
		"这张图片是哪里拍的",
		"生成式模型是怎么训练的",
		"这个头像挺好看",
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
	}
	if imageGenHowToHint("今天天气不错") != "" {
		t.Fatal("hint offered for ordinary chat")
	}
}
