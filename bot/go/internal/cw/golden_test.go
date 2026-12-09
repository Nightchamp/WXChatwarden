package cw

import (
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"
)

// goldenCase is one call recorded from the retired Python bot (generator:
// bot/go/tools/golden/gen_pure.py, removed after v3.214; see git history).
type goldenCase struct {
	Fn   string          `json:"fn"`
	Args []any           `json:"args"`
	Out  json.RawMessage `json:"out"`
	Err  string          `json:"err"`
}

func gs(a []any, i int) string {
	s, _ := a[i].(string)
	return s
}

func gi(a []any, i int) int64 {
	f, _ := a[i].(float64)
	return int64(f)
}

func optStr(s string, ok bool) any {
	if !ok {
		return nil
	}
	return s
}

func strList(items []string) []string {
	if items == nil {
		return []string{}
	}
	return items
}

func specDict(sp *HistorySpec) any {
	if sp == nil {
		return nil
	}
	if sp.Mode != "" {
		return map[string]any{"mode": sp.Mode, "source": sp.Source}
	}
	return map[string]any{"start_ts": sp.StartTS, "end_ts": sp.EndTS, "start_text": sp.StartText,
		"end_text": sp.EndText, "source": sp.Source}
}

func parsedDict(p mdParsed) any {
	if p == nil {
		return nil
	}
	out := map[string]any{}
	for k, v := range p {
		out[k] = strList(v)
	}
	return out
}

func errResult(err error) (any, string) {
	if e, ok := err.(*MemoryDocError); ok {
		return nil, "MemoryDocError:" + e.Kind
	}
	return nil, pyrt.ErrName(err)
}

func toStrMap(v any) map[string]string {
	out := map[string]string{}
	if m, ok := v.(map[string]any); ok {
		for k, x := range m {
			out[k], _ = x.(string)
		}
	}
	return out
}

func toStrSlice(v any) []string {
	var out []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			s, _ := x.(string)
			out = append(out, s)
		}
	}
	return out
}

func toJSONMap(v any) map[string]any {
	raw, _ := json.Marshal(v)
	var m map[string]any
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	d.Decode(&m)
	return m
}

var goldenFns = map[string]func(a []any) (any, string){
	"explicit_agent_reach_intent": func(a []any) (any, string) { return explicitAgentReachIntent(gs(a, 0)), "" },
	"external_feedback_agent_reach_intent": func(a []any) (any, string) {
		return externalFeedbackAgentReachIntent(gs(a, 0), ""), ""
	},
	"is_agent_reach_marker":      func(a []any) (any, string) { return isAgentReachMarker(gs(a, 0)), "" },
	"vision_agent_reach_context": func(a []any) (any, string) { return optStr(visionAgentReachContext(gs(a, 0))), "" },
	"split_agent_reach_reply":    func(a []any) (any, string) { return strList(splitAgentReachReply(gs(a, 0), 0)), "" },
	"split_agent_reach_reply/300": func(a []any) (any, string) {
		return strList(splitAgentReachReply(gs(a, 0), int(gi(a, 1)))), ""
	},
	"is_runtime_identity_query":      func(a []any) (any, string) { return isRuntimeIdentityQuery(gs(a, 0)), "" },
	"owner_explicit_task_request":    func(a []any) (any, string) { return ownerExplicitTaskRequest(gs(a, 0)), "" },
	"split_formal_reply":             func(a []any) (any, string) { return strList(splitFormalReply(gs(a, 0))), "" },
	"split_formal_reply/200":         func(a []any) (any, string) { return strList(_split_wechat_reply_text(gs(a, 0), int(gi(a, 1)))), "" },
	"_normalize_outgoing_bot_text":   func(a []any) (any, string) { return _normalize_outgoing_bot_text(gs(a, 0)), "" },
	"_collapse_outgoing_blank_lines": func(a []any) (any, string) { return _collapse_outgoing_blank_lines(gs(a, 0)), "" },
	"_quoted_bot_current_text":       func(a []any) (any, string) { return _quoted_bot_current_text(gs(a, 0)), "" },
	"_quoted_bot_reaction_only":      func(a []any) (any, string) { return _quoted_bot_reaction_only(gs(a, 0)), "" },
	"is_image_gen_marker":            func(a []any) (any, string) { return isImageGenMarker(gs(a, 0)), "" },
	"is_internal_image_gen_marker_like": func(a []any) (any, string) {
		return isInternalImageGenMarkerLike(gs(a, 0)), ""
	},
	"image_gen_aspect_ratio":    func(a []any) (any, string) { return imageGenAspectRatio(gs(a, 0)), "" },
	"image_gen_explicit_prompt": func(a []any) (any, string) { return optStr(imageGenExplicitPrompt(gs(a, 0))), "" },
	"image_gen_explicit_prompt/bot": func(a []any) (any, string) {
		return optStr(imageGenExplicitPrompt(gs(a, 0), gs(a, 1), gs(a, 2))), ""
	},
	"image_gen_prompt":                func(a []any) (any, string) { return imageGenPrompt(gs(a, 0)), "" },
	"image_edit_prompt":               func(a []any) (any, string) { return imageEditPrompt(gs(a, 0)), "" },
	"image_edit_intent":               func(a []any) (any, string) { return imageEditIntent(gs(a, 0)), "" },
	"_image_edit_correction_intent":   func(a []any) (any, string) { return _image_edit_correction_intent(gs(a, 0)), "" },
	"image_edit_followup_intent":      func(a []any) (any, string) { return imageEditFollowupIntent(gs(a, 0)), "" },
	"image_edit_needs_recent_context": func(a []any) (any, string) { return imageEditNeedsRecentContext(gs(a, 0)), "" },
	"image_edit_contextual_prompt": func(a []any) (any, string) {
		return imageEditContextualPrompt(gs(a, 0), gs(a, 1)), ""
	},
	"image_gen_routed_prompt": func(a []any) (any, string) { return imageGenRoutedPrompt(gs(a, 0), gs(a, 1)), "" },
	"_normalize_wechat_chat_reply": func(a []any) (any, string) {
		return _normalize_wechat_chat_reply(gs(a, 0), gs(a, 1)), ""
	},
	"_group_history_semantic_candidate": func(a []any) (any, string) {
		return _group_history_semantic_candidate(gs(a, 0)), ""
	},
	"_group_history_unread_count": func(a []any) (any, string) {
		n, ok := _group_history_unread_count(gs(a, 0))
		if !ok {
			return nil, ""
		}
		return n, ""
	},
	"_group_history_absence_request":   func(a []any) (any, string) { return _group_history_absence_request(gs(a, 0)), "" },
	"_history_intent_shadow_candidate": func(a []any) (any, string) { return _history_intent_shadow_candidate(gs(a, 0)), "" },
	"_group_history_sanitize_message":  func(a []any) (any, string) { return _group_history_sanitize_message(gs(a, 0)), "" },
	"_normalize_wechat_history_summary": func(a []any) (any, string) {
		return _normalize_wechat_history_summary(gs(a, 0)), ""
	},
	"owner_group_history_request":   func(a []any) (any, string) { return ownerGroupHistoryRequest(gs(a, 0)), "" },
	"_wechat_human_feel_turn_block": func(a []any) (any, string) { return _wechat_human_feel_turn_block(gs(a, 0)), "" },
	"_v317_is_sensitive_text":       func(a []any) (any, string) { return _v317_is_sensitive_text(gs(a, 0)), "" },
	"_v317_fact_candidate":          func(a []any) (any, string) { return _v317_fact_candidate(gs(a, 0)), "" },
	"_v340_group_memory_candidate":  func(a []any) (any, string) { return _v340_group_memory_candidate(gs(a, 0)), "" },
	"_v317_sender_wxid":             func(a []any) (any, string) { return _v317_sender_wxid(gs(a, 0)), "" },
	"_v317_sender_wxid/db":          func(a []any) (any, string) { return _v317_sender_wxid(gs(a, 0)), "" },
	"_v317_clean_text":              func(a []any) (any, string) { return _v317_clean_text(gs(a, 0), _V317_RECENT_MAX_CHARS), "" },
	"is_owner_task_request":         func(a []any) (any, string) { return isOwnerTaskRequest(gs(a, 0), nil), "" },
	"pt.recall_terms":               func(a []any) (any, string) { return strList(ptRecallTerms(gs(a, 0))), "" },
	"pt.validate_summary":           func(a []any) (any, string) { return ptValidateSummary(gs(a, 0)), "" },
	"pt._gap_text":                  func(a []any) (any, string) { return ptGapText(a[0].(float64)), "" },
	"md.validate_summary":           func(a []any) (any, string) { return memoryDocValidateSummary(gs(a, 0)), "" },
	"md._strip_fence":               func(a []any) (any, string) { return mdStripFence(gs(a, 0)), "" },
	"oj.is_stop_command":            func(a []any) (any, string) { return ownerJobsIsStopCommand(gs(a, 0)), "" },
	"oj._human_size":                func(a []any) (any, string) { return ojHumanSize(gi(a, 0)), "" },
	"oj._failure_text": func(a []any) (any, string) {
		return ojFailureText(gs(a, 0), toJSONMap(a[1])), ""
	},
	"parse_group_history_summary_request": func(a []any) (any, string) {
		now, err := time.Parse(time.RFC3339, gs(a, 1))
		if err != nil {
			panic(err)
		}
		return specDict(parseGroupHistorySummaryRequest(gs(a, 0), now)), ""
	},
	"_group_history_parse_classifier_datetime": func(a []any) (any, string) {
		t, ok := _group_history_parse_classifier_datetime(gs(a, 0))
		if !ok {
			return nil, ""
		}
		return t.Format("2006-01-02T15:04:05-07:00"), ""
	},
	"format_msg_type": func(a []any) (any, string) { return store.FormatMsgType(gi(a, 0)), "" },
	"split_type": func(a []any) (any, string) {
		x, y := store.SplitType(gi(a, 0))
		return []int64{x, y}, ""
	},
	"md.parse_doc/member": func(a []any) (any, string) {
		return parsedDict(memoryDocParse(gs(a, 0), toStrSlice(a[1]))), ""
	},
	"md.parse_doc/group": func(a []any) (any, string) {
		return parsedDict(memoryDocParse(gs(a, 0), toStrSlice(a[1]))), ""
	},
	"md.validate_member_output": func(a []any) (any, string) {
		out, err := memoryDocValidateMember(gs(a, 0), toStrMap(a[1]), int(gi(a, 2)))
		if err != nil {
			return errResult(err)
		}
		return out, ""
	},
	"md.validate_group_output": func(a []any) (any, string) {
		out, err := memoryDocValidateGroup(gs(a, 0))
		if err != nil {
			return errResult(err)
		}
		return out, ""
	},
	"md.render_member_for_chat":  func(a []any) (any, string) { return memoryDocRenderMemberForChat(gs(a, 0), gs(a, 1)), "" },
	"md.render_member_for_owner": func(a []any) (any, string) { return memoryDocRenderMemberForOwner(gs(a, 0)), "" },
	"md.render_group":            func(a []any) (any, string) { return memoryDocRenderGroup(gs(a, 0)), "" },
	"md._to_prompt_tags":         func(a []any) (any, string) { return mdToPromptTags(gs(a, 0), toStrMap(a[1])), "" },
	"md.fallback_summary":        func(a []any) (any, string) { return memoryDocFallbackSummary(gs(a, 0), gs(a, 1)), "" },
	"md._sample":                 func(a []any) (any, string) { return strList(mdSample(toStrSlice(a[0]), int(gi(a, 1)))), "" },
	"img._format": func(a []any) (any, string) {
		f := imageFormat(unhex(gs(a, 0)))
		if f == "" {
			return nil, ""
		}
		return f, ""
	},
	"img._vision_dimensions": func(a []any) (any, string) {
		w, h, ok := imageVisionDimensions(unhex(gs(a, 0)))
		if !ok {
			return nil, ""
		}
		return []int{w, h}, ""
	},
	"img._wxgf_partition": func(a []any) (any, string) {
		out, err := wxgfPartition(unhex(gs(a, 0)))
		if err != nil {
			return nil, "RuntimeError"
		}
		return hex.EncodeToString(out), ""
	},
	"img._vision_bytes_are_tiny/160/12000": func(a []any) (any, string) {
		os.Setenv("CW_V396_THUMB_MIN_LONG_EDGE", "160")
		os.Setenv("CW_V396_THUMB_MIN_PIXELS", "12000")
		defer os.Unsetenv("CW_V396_THUMB_MIN_LONG_EDGE")
		defer os.Unsetenv("CW_V396_THUMB_MIN_PIXELS")
		return imageBytesAreTiny(unhex(gs(a, 0))), ""
	},
	"img._vision_bytes_are_tiny/10/1": func(a []any) (any, string) {
		os.Setenv("CW_V396_THUMB_MIN_LONG_EDGE", "10")
		os.Setenv("CW_V396_THUMB_MIN_PIXELS", "1")
		defer os.Unsetenv("CW_V396_THUMB_MIN_LONG_EDGE")
		defer os.Unsetenv("CW_V396_THUMB_MIN_PIXELS")
		return imageBytesAreTiny(unhex(gs(a, 0))), ""
	},
}

func init() {
	goldenFns["emo._parse_meta"] = func(a []any) (any, string) {
		m, err := parseEmoticonMeta(&store.Event{LocalType: gi(a, 0), RawContent: gs(a, 1)})
		if err != nil {
			return nil, "RuntimeError"
		}
		return m.asMap(), ""
	}
	goldenFns["emo._host_allowed"] = func(a []any) (any, string) {
		p := &EmoticonPipeline{allowedSuffixes: []string{"qq.com", "qpic.cn", "weixin.qq.com", "wechat.com"}}
		return p.hostAllowed(gs(a, 0)), ""
	}
	goldenFns["emo.b64loose"] = func(a []any) (any, string) {
		out, err := pyB64DecodeLoose(gs(a, 0) + "===")
		if err != nil {
			return nil, pyrt.ErrName(err)
		}
		return hex.EncodeToString(out), ""
	}
}

func init() {
	b := func(fn func(string) bool) func(a []any) (any, string) {
		return func(a []any) (any, string) { return fn(gs(a, 0)), "" }
	}
	goldenFns["wt._wants_next_image"] = b(_wants_next_image)
	goldenFns["wt._v3168_explicit_deictic_image_question"] = b(_v3168_explicit_deictic_image_question)
	goldenFns["wt._v3192_sticker_make_target"] = b(_v3192_sticker_make_target)
	goldenFns["wt._adjacent_media_reference_intent"] = b(_adjacent_media_reference_intent)
	goldenFns["wt._v3211_burst_image_ask"] = b(_v3211_burst_image_ask)
	goldenFns["wt._TEXT_TO_IMAGE_CREATE_INTENT"] = b(_TEXT_TO_IMAGE_CREATE_INTENT.Has)
	goldenFns["wt._v3172_profile_request"] = func(a []any) (any, string) { return optStr(_v3172_profile_request(gs(a, 0))), "" }
	goldenFns["wt._v3109_personality_command_arg"] = func(a []any) (any, string) {
		return optStr(_v3109_personality_command_arg(gs(a, 0), "小助手")), ""
	}
	goldenFns["wt._v3100_newcomers_from_system_text"] = func(a []any) (any, string) {
		return _v3100_newcomers_from_system_text(gs(a, 0)), ""
	}
}

func unhex(s string) []byte {
	b, _ := hex.DecodeString(s)
	return b
}

func normJSON(t *testing.T, v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

func TestGoldenPure(t *testing.T) {
	time.Local = pyrt.MustZone("Asia/Shanghai")
	f, err := os.Open("testdata/golden_pure.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	fails := map[string]int{}
	shown := map[string]int{}
	for _, c := range cases {
		fn, ok := goldenFns[c.Fn]
		if !ok {
			t.Errorf("no Go adapter for %s", c.Fn)
			goldenFns[c.Fn] = func([]any) (any, string) { return nil, "skip" }
			continue
		}
		var got any
		var gotErr string
		func() {
			defer func() {
				if r := recover(); r != nil {
					gotErr = fmt.Sprint("panic: ", r)
				}
			}()
			got, gotErr = fn(c.Args)
		}()
		if gotErr == "skip" {
			continue
		}
		var want any
		if len(c.Out) > 0 {
			json.Unmarshal(c.Out, &want)
		}
		if gotErr != c.Err || (c.Err == "" && !reflect.DeepEqual(normJSON(t, got), want)) {
			fails[c.Fn]++
			if shown[c.Fn] < 3 {
				shown[c.Fn]++
				argText, _ := json.Marshal(c.Args)
				if len(argText) > 300 {
					argText = append(argText[:300], "..."...)
				}
				gotText, _ := json.Marshal(normJSON(t, got))
				if len(gotText) > 400 {
					gotText = append(gotText[:400], "..."...)
				}
				wantText := string(c.Out)
				if len(wantText) > 400 {
					wantText = wantText[:400] + "..."
				}
				t.Errorf("%s(%s)\n  got  %s err=%q\n  want %s err=%q", c.Fn, argText, gotText, gotErr, wantText, c.Err)
			}
		}
	}
	for fn, n := range fails {
		t.Logf("FAIL %-40s %d", fn, n)
	}
	t.Logf("%d cases, %d functions failing", len(cases), len(fails))
}
