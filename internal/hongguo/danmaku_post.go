package hongguo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

// PostDanmakuRequest describes a timeline danmaku submission to Hongguo.
type PostDanmakuRequest struct {
	SeriesID   string
	VID        string
	Text       string
	OffsetMS   int64
	DurationMS int64
}

// PostDanmakuResult holds the created comment ID and the local Danmaku item
// ready for immediate playback display.
type PostDanmakuResult struct {
	CommentID string
	Item      Danmaku
}

const (
	danmakuPostPath   = "/novel/commentapi/comment/add/v1/"
	danmakuPostMaxLen = 50
)

var (
	danmakuPostIDPattern   = regexp.MustCompile(`^[1-9][0-9]{5,29}$`)
	danmakuSafeCodePattern = regexp.MustCompile(`^-?\d{1,6}$`)
)

// PostDanmaku publishes a timeline danmaku to an episode using the signed-in
// Hongguo account cookie and signed 7.3.9.32 write request.
func PostDanmaku(ctx context.Context, cookie string, req PostDanmakuRequest) (*PostDanmakuResult, error) {
	cleanedCookie, err := validateAccountCookie(cookie)
	if err != nil {
		return nil, err
	}
	seriesID := strings.TrimSpace(req.SeriesID)
	vid := strings.TrimSpace(req.VID)
	if !danmakuPostIDPattern.MatchString(seriesID) || !danmakuPostIDPattern.MatchString(vid) {
		return nil, errors.New("剧集或分集编号无效")
	}
	if hasForbiddenControlChars(req.Text) {
		return nil, errors.New("弹幕内容包含不支持的控制字符")
	}
	trimmed := strings.TrimSpace(req.Text)
	runeCount := utf8.RuneCountInString(trimmed)
	if runeCount < 1 || runeCount > danmakuPostMaxLen {
		return nil, errors.New("弹幕需为 1–50 字")
	}
	if req.OffsetMS < 0 {
		return nil, errors.New("弹幕时间位置无效")
	}
	offsetMS := req.OffsetMS
	if req.DurationMS > 0 {
		if offsetMS > req.DurationMS+5000 {
			return nil, errors.New("弹幕时间位置超出本集时长")
		}
		if offsetMS >= req.DurationMS {
			offsetMS = req.DurationMS - 1
		}
	}

	bodyBytes, err := json.Marshal(map[string]any{
		"aid":           8662,
		"group_id":      vid,
		"group_type":    30,
		"data_type":     20,
		"commit_source": 1500,
		"text":          trimmed,
		"business_param": map[string]any{
			"book_id":          seriesID,
			"ignore_urge_rule": false,
			"offset":           offsetMS,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("构造弹幕请求失败：%w", err)
	}

	extraHeaders := map[string]string{
		"comment-source": "4",
		"server-channel": "18",
	}
	raw, err := doSignedAccountJSON(ctx, http.MethodPost, accountAPIHost, danmakuPostPath, nil, bodyBytes, cleanedCookie, extraHeaders)
	if err != nil {
		return nil, err
	}
	if authErr := detectAccountAuthError(raw); authErr != nil {
		return nil, authErr
	}
	data, err := checkDanmakuPostResponse(raw)
	if err != nil {
		return nil, err
	}

	commentID := extractPostedCommentID(data)
	return &PostDanmakuResult{
		CommentID: commentID,
		Item: Danmaku{
			Time:  float64(offsetMS) / 1000,
			Text:  trimmed,
			Color: "#FFFFFF",
		},
	}, nil
}

func hasForbiddenControlChars(s string) bool {
	for _, r := range s {
		if (r < 0x20 && r != '\n') || (r >= 0x7f && r <= 0x9f) {
			return true
		}
	}
	return false
}

func checkDanmakuPostResponse(payload map[string]any) (map[string]any, error) {
	if payload == nil {
		return nil, errors.New("发送弹幕失败：响应格式异常")
	}
	data, _ := payload["data"].(map[string]any)
	detail := ""
	if data != nil {
		detail = cleanAccountText(accountFirstNonEmpty(jsonString(data["description"]), jsonString(data["message"])))
	}
	if detail == "" {
		detail = cleanAccountText(accountFirstNonEmpty(jsonString(payload["message"]), jsonString(payload["msg"])))
	}

	var code string
	if data != nil {
		if c := strings.TrimSpace(jsonString(data["error_code"])); c != "" && c != "0" {
			code = c
		}
	}
	topCodeRaw, hasTopCode := payload["code"]
	topCode := strings.TrimSpace(jsonString(topCodeRaw))
	if code == "" {
		if topCode != "" && topCode != "0" {
			code = topCode
		} else if c := strings.TrimSpace(jsonString(payload["error_code"])); c != "" && c != "0" {
			code = c
		}
	}
	if code != "" {
		if code == "1009" {
			return nil, fmt.Errorf("%w（错误码 %s）", ErrAccountExpired, code)
		}
		if isAuthFailureMessage(detail) {
			return nil, fmt.Errorf("%w：%s", ErrAccountExpired, detail)
		}
		if danmakuSafeCodePattern.MatchString(code) {
			if detail != "" {
				return nil, fmt.Errorf("发送弹幕失败：%s（错误码 %s）", detail, code)
			}
			return nil, fmt.Errorf("发送弹幕失败（错误码 %s）", code)
		}
		return nil, errors.New("发送弹幕失败")
	}
	if !hasTopCode || topCode != "0" {
		if isAuthFailureMessage(detail) {
			return nil, fmt.Errorf("%w：%s", ErrAccountExpired, detail)
		}
		if detail != "" && !strings.EqualFold(detail, "success") {
			return nil, fmt.Errorf("发送弹幕失败：%s", detail)
		}
		return nil, errors.New("发送弹幕失败：响应缺少状态码")
	}
	return data, nil
}

func extractPostedCommentID(data map[string]any) string {
	if data == nil {
		return ""
	}
	if comment, ok := data["comment"].(map[string]any); ok && comment != nil {
		if id := accountFirstNonEmpty(jsonString(comment["comment_id_str"]), jsonString(comment["comment_id"])); id != "" {
			return strings.TrimSpace(id)
		}
	}
	return strings.TrimSpace(accountFirstNonEmpty(jsonString(data["comment_id_str"]), jsonString(data["comment_id"])))
}
