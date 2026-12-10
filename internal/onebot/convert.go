// Package onebot 实现 OneBot v11 协议层：把 QQ 上游事件转换成 OneBot 事件
// （convert.go），把下游动作翻译成 QQ 接口调用（api.go），并提供事件总线
// （event.go）与正向/反向 WebSocket 收发（server.go / client.go）。
package onebot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"goqbot/internal/botgo/dto"

	"goqbot/internal/idmap"
	"goqbot/internal/prettylog"
	"goqbot/internal/stats"
)

// seenMsgLimit 群消息 qq_msg_id 去重缓存上限（防 GROUP_AT 与 GROUP_MESSAGE 重复上报）
const seenMsgLimit = 5000

// atOpenIDRE 匹配 QQ 正文内的 @ 标记，新旧语法都识别：
//   - 旧语法（官方标注废弃中）：<@openid> / <@!openid>
//   - 新语法：<qqbot-at-user id="openid" /> 与 <qqbot-at-everyone />
var atOpenIDRE = regexp.MustCompile(`<@!?[^>]+>|<qqbot-at-user\s+[^>]*?/?>|<qqbot-at-everyone\s*/?>`)

// atUserIDRE 从 <qqbot-at-user ... id="xxx" ... /> 里取 id 属性（兼容单/双引号）
var atUserIDRE = regexp.MustCompile(`\bid\s*=\s*["']([^"']*)["']`)

// Converter 把 QQ 事件转换为 OneBot v11 事件并推入 EventBus
type Converter struct {
	ids         *idmap.Store
	bus         *EventBus
	selfID      func() int64
	mentionMode string  // strip | raw | at，入站 @ 标记（<@openid> / <qqbot-at-user>）的处理方式
	msgFormat   string  // array 或 string
	downtime    string  // 全下游掉线时回发 QQ 的兜底文本，空=关闭
	caller      *Caller // 用于兜底时直接调用 QQ 发送

	botMu     sync.RWMutex
	botOpenID string // READY 后的机器人 openid，at 模式映射 self_id
	botName   string // READY 后的机器人用户名，at 段 name 回退

	seenMu    sync.Mutex
	seen      map[string]struct{}
	seenOrder []string

	developerOpenID string // 机器人开发者的 OpenID，用来判断开发者在群里是不是群主/管理员
}

// SetDeveloperOpenID 设置机器人开发者（机器人账号的管理员）的 OpenID。
// 开发者在某个群里发言时，按 TA 的群身份决定这个群每条消息可被动回复的次数：群主/管理员为 50 次，否则 5 次
func (c *Converter) SetDeveloperOpenID(openid string) {
	c.developerOpenID = strings.TrimSpace(openid)
}

// NewConverter 创建转换器。mentionMode 为 strip / raw / at（其它值按 strip）。
func NewConverter(ids *idmap.Store, bus *EventBus, selfID func() int64, mentionMode, msgFormat, downtime string, caller *Caller) *Converter {
	if msgFormat == "" {
		msgFormat = "array"
	}
	switch strings.ToLower(strings.TrimSpace(mentionMode)) {
	case "raw", "at", "strip":
		mentionMode = strings.ToLower(strings.TrimSpace(mentionMode))
	default:
		mentionMode = "strip"
	}
	return &Converter{
		ids:         ids,
		bus:         bus,
		selfID:      selfID,
		mentionMode: mentionMode,
		msgFormat:   msgFormat,
		downtime:    downtime,
		caller:      caller,
		seen:        make(map[string]struct{}),
	}
}

// SetBotIdentity 由 READY 写入机器人 openid 与用户名，供 at 模式把 <@官机> 映射为 self_id。
func (c *Converter) SetBotIdentity(openid, name string) {
	c.botMu.Lock()
	defer c.botMu.Unlock()
	c.botOpenID = openid
	c.botName = name
}

// botIdentity 返回 READY 后记录的机器人 openid 与昵称
func (c *Converter) botIdentity() (openid, name string) {
	c.botMu.RLock()
	defer c.botMu.RUnlock()
	return c.botOpenID, c.botName
}

// Segment OneBot v11 消息段，序列化为 {"type":"at","data":{"qq":"123"}}
type Segment struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// Message OneBot v11 消息段数组（主用格式）
type Message []Segment

// MarshalJSON 始终序列化为 array；空消息输出 [] 而非 null
func (m Message) MarshalJSON() ([]byte, error) {
	if len(m) == 0 {
		return []byte("[]"), nil
	}
	return json.Marshal([]Segment(m))
}

// messageField 返回 message 字段值，始终返回段数组（OneBot v11 标准要求）。
// 若需 CQ 字符串，raw_message 字段始终包含；配置 message_format=string 时额外输出 message_cq 字段。
func (c *Converter) messageField(segs Message, _ string) any {
	return segs
}

// messageCQField 当 msgFormat 为 string 时返回 CQ 字符串，否则返回 nil（不输出该字段）
func (c *Converter) messageCQField(raw string) map[string]any {
	if c.msgFormat == "string" {
		return map[string]any{"message_cq": raw}
	}
	return nil
}

// nick 提取发送者昵称：优先 Author.Username，回退 Member.Nick
func nick(data *dto.Message) string {
	if data.Author != nil && data.Author.Username != "" {
		return data.Author.Username
	}
	if data.Member != nil && data.Member.Nick != "" {
		return data.Member.Nick
	}
	return ""
}

// memberNick 群内昵称（author.member_nickname），作为 OneBot 的群名片 card
func memberNick(data *dto.Message) string {
	if data.Author != nil {
		return data.Author.MemberNickname
	}
	return ""
}

// avatarOf 发送者头像地址（author.avatar），没有时为空
func avatarOf(data *dto.Message) string {
	if data.Author != nil {
		return data.Author.Avatar
	}
	return ""
}

// isBotAuthor 发送者是不是机器人（author.bot）
func isBotAuthor(data *dto.Message) bool {
	return data.Author != nil && data.Author.Bot
}

// cqEscape 转义 CQ 码文本
func cqEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "[", "&#91;", "]", "&#93;")
	return r.Replace(s)
}

// cqParamEscape 转义 CQ 参数值（比文本多转义逗号，避免 name 拆段）
func cqParamEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "[", "&#91;", "]", "&#93;", ",", "&#44;")
	return r.Replace(s)
}

// ImageFileID 由附件 FileName 生成 go-cqhttp 风格的 file 字段（<md5>.image），与 Gensokyo 对齐
func ImageFileID(fileName string) string {
	id := fileName
	for _, ext := range []string{"{", "}", ".png", ".jpg", ".gif", "-"} {
		id = strings.ReplaceAll(id, ext, "")
	}
	return id + ".image"
}

// markSeen 按 QQ msg_id 去重；已存在返回 true
func (c *Converter) markSeen(qqMsgID string) bool {
	if qqMsgID == "" {
		return false
	}
	c.seenMu.Lock()
	defer c.seenMu.Unlock()
	if _, ok := c.seen[qqMsgID]; ok {
		return true
	}
	c.seen[qqMsgID] = struct{}{}
	c.seenOrder = append(c.seenOrder, qqMsgID)
	for len(c.seenOrder) > seenMsgLimit {
		oldest := c.seenOrder[0]
		c.seenOrder = c.seenOrder[1:]
		delete(c.seen, oldest)
	}
	return false
}

// recentMsgSplitRE 按 "=== 消息 N ===" 分块（102 聊天记录 / 103 最近十条摘要共用）
var recentMsgSplitRE = regexp.MustCompile(`(?s)===\s*消息\s*\d+\s*===`)

// faceMarkupRE 剥离 QQ 摘要内联表情标记 <faceType=...>
var faceMarkupRE = regexp.MustCompile(`<faceType=[^>]*>`)

// attachLineRE 匹配摘要中的附件行：[附件N] 类型:图片 ... URL:https://...
var attachLineRE = regexp.MustCompile(`\[附件\d+\]\s*类型:(\S+)\s+.*?URL:(\S+)`)

// forwardBlock 合并转发摘要中的单条消息
type forwardBlock struct {
	Content string          // 正文文本（已剥离 face 标记）
	Sender  string          // 发送者昵称，103 场景常为空
	Atts    []forwardAttach // 附件（102 可能有）
}

// forwardAttach 摘要文本中解析出的附件
type forwardAttach struct {
	Type string // 图片 / 视频 / 语音 等
	URL  string
}

// forwardSummaryOf 取 QQ 102/103 合并转发摘要纯文本。
// 103：来自 msg_elements；102：来自顶层 content；兜底：content 含「=== 消息」亦视为摘要。
func forwardSummaryOf(data *dto.Message) (text string, ok bool) {
	if data == nil {
		return "", false
	}
	switch {
	case data.QQMessageType == 103 || len(data.MsgElements) > 0:
		var b strings.Builder
		for _, el := range data.MsgElements {
			if el == nil || el.Content == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(el.Content)
		}
		text = b.String()
		if text != "" {
			return text, true
		}
	case data.QQMessageType == 102:
		if strings.Contains(data.Content, "=== 消息") || strings.Contains(data.Content, "的聊天记录]") {
			return data.Content, true
		}
	}
	if strings.Contains(data.Content, "=== 消息") {
		return data.Content, true
	}
	return "", false
}

// parseForwardSummary 统一解析 102/103 摘要纯文本为标题 + 分块。
func parseForwardSummary(text string) (title string, blocks []forwardBlock) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil
	}
	loc := recentMsgSplitRE.FindStringIndex(text)
	if loc != nil && loc[0] > 0 {
		head := strings.TrimSpace(text[:loc[0]])
		if strings.HasPrefix(head, "[") && strings.HasSuffix(head, "的聊天记录]") {
			title = strings.TrimSuffix(strings.TrimPrefix(head, "["), "]")
		}
	}
	for _, blk := range recentMsgSplitRE.Split(text, -1) {
		blk = strings.TrimSpace(blk)
		if blk == "" {
			continue
		}
		fb := parseForwardBlock(blk)
		if fb.Content == "" && fb.Sender == "" && len(fb.Atts) == 0 {
			continue
		}
		blocks = append(blocks, fb)
	}
	return title, blocks
}

// parseForwardBlock 从单块提取 [消息内容]、[发送者]（按行）、[附件N]
func parseForwardBlock(blk string) forwardBlock {
	const cMark, sMark = "[消息内容]", "[发送者]"
	var fb forwardBlock

	// 先抽附件行，避免并入正文/发送者
	for _, m := range attachLineRE.FindAllStringSubmatch(blk, -1) {
		if len(m) >= 3 {
			fb.Atts = append(fb.Atts, forwardAttach{Type: m[1], URL: m[2]})
		}
	}
	blk = attachLineRE.ReplaceAllString(blk, "")

	ci := strings.Index(blk, cMark)
	si := strings.Index(blk, sMark)
	if ci >= 0 {
		end := len(blk)
		if si > ci {
			end = si
		}
		content := strings.TrimSpace(blk[ci+len(cMark) : end])
		content = faceMarkupRE.ReplaceAllString(content, "")
		fb.Content = strings.TrimSpace(content)
	}
	if si >= 0 {
		rest := blk[si+len(sMark):]
		// 只取该行昵称，不贪到后续行
		if i := strings.IndexAny(rest, "\r\n"); i >= 0 {
			rest = rest[:i]
		}
		fb.Sender = strings.TrimSpace(rest)
	}
	return fb
}

// buildForwardNodes 把摘要分块转为 OneBot v11 node 数组
func buildForwardNodes(blocks []forwardBlock, ts int64) []map[string]any {
	nodes := make([]map[string]any, 0, len(blocks))
	for _, b := range blocks {
		var segs Message
		if b.Content != "" {
			segs = append(segs, Segment{Type: "text", Data: map[string]any{"text": b.Content}})
		}
		for _, a := range b.Atts {
			url := a.URL
			if url == "" {
				continue
			}
			if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
				url = "https://" + url
			}
			typ := "image"
			switch {
			case strings.Contains(a.Type, "视频"):
				typ = "video"
			case strings.Contains(a.Type, "语音"), strings.Contains(a.Type, "音频"):
				typ = "record"
			}
			segs = append(segs, Segment{Type: typ, Data: map[string]any{"url": url, "file": url}})
		}
		if len(segs) == 0 {
			segs = Message{{Type: "text", Data: map[string]any{"text": ""}}}
		}
		nick := b.Sender
		if nick == "" {
			nick = "群消息"
		}
		nodes = append(nodes, map[string]any{
			"type": "node",
			"data": map[string]any{
				"user_id":  int64(0),
				"nickname": nick,
				"content":  segs,
				"time":     ts,
			},
		})
	}
	return nodes
}

// parseRecentMessages 兼容旧字段：从 msg_elements 解析 recent_messages（103 向后兼容）
func (c *Converter) parseRecentMessages(elements []*dto.MsgElement) []map[string]any {
	var b strings.Builder
	for _, el := range elements {
		if el == nil || el.Content == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(el.Content)
	}
	_, blocks := parseForwardSummary(b.String())
	if len(blocks) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(blocks))
	for i, fb := range blocks {
		out = append(out, map[string]any{
			"index":   i + 1,
			"sender":  fb.Sender,
			"content": fb.Content,
			"message": c.messageField(Message{{Type: "text", Data: map[string]any{"text": fb.Content}}}, fb.Content),
		})
	}
	return out
}

// eventUnix 取事件时间秒级 unix，解析失败则用当前时间
func eventUnix(data *dto.Message) int64 {
	if data != nil {
		if t, err := data.Timestamp.Time(); err == nil && !t.IsZero() {
			return t.Unix()
		}
	}
	return time.Now().Unix()
}

// cleanMentionMarkup 去掉 QQ 内嵌 @ 标记（openid 非纯数字，ETLInput 的 <@!\d+> 无法覆盖）
func cleanMentionMarkup(s string) string {
	s = atOpenIDRE.ReplaceAllString(s, "")
	return strings.Trim(s, " \u00A0")
}

// mentionID 从 @ 标记取出内部 id：<@id> / <@!id> / <qqbot-at-user id="id" />；
// <qqbot-at-everyone /> 返回 "everyone"（resolveMention 映射为 at all）。
func mentionID(token string) string {
	switch {
	case strings.HasPrefix(token, "<qqbot-at-everyone"):
		return "everyone"
	case strings.HasPrefix(token, "<qqbot-at-user"):
		if m := atUserIDRE.FindStringSubmatch(token); m != nil {
			return m[1]
		}
		return ""
	}
	s := strings.TrimSuffix(strings.TrimPrefix(token, "<@"), ">")
	return strings.TrimPrefix(s, "!")
}

// mentionIndex 用 mentions 的 ID / MemberOpenID 建表，供 at 模式填 qq 与 name
func mentionIndex(data *dto.Message) map[string]*dto.User {
	m := make(map[string]*dto.User)
	if data == nil {
		return m
	}
	for _, u := range data.Mentions {
		if u == nil {
			continue
		}
		if u.ID != "" {
			m[u.ID] = u
		}
		if u.MemberOpenID != "" {
			m[u.MemberOpenID] = u
		}
	}
	return m
}

// resolveMention 把 <@id> 解析为 OneBot at 的 qq 与 name
func (c *Converter) resolveMention(id string, byID map[string]*dto.User) (qq, name string) {
	lower := strings.ToLower(id)
	if lower == "everyone" || lower == "all" {
		return "all", ""
	}
	botOpenID, botName := c.botIdentity()
	u := byID[id]
	isBot := (u != nil && u.IsYou) || (botOpenID != "" && id == botOpenID)
	if isBot {
		qq = strconv.FormatInt(c.selfID(), 10)
		if u != nil && u.Username != "" {
			name = u.Username
		} else {
			name = botName
		}
		return qq, name
	}
	if u != nil && u.Username != "" {
		name = u.Username
	}
	openid := id
	if u != nil {
		if u.ID != "" {
			openid = u.ID
		} else if u.MemberOpenID != "" {
			openid = u.MemberOpenID
		}
	}
	qq = strconv.FormatInt(c.ids.ID(openid), 10)
	return qq, name
}

// splitMentions 按位置把 content 切成 text / at 段，并同步生成 CQ
func (c *Converter) splitMentions(data *dto.Message, content string) (Message, string) {
	if content == "" {
		return nil, ""
	}
	byID := mentionIndex(data)
	var segs Message
	var raw strings.Builder
	appendText := func(s string) {
		if s == "" {
			return
		}
		segs = append(segs, Segment{Type: "text", Data: map[string]any{"text": s}})
		raw.WriteString(cqEscape(s))
	}
	appendAt := func(qq, name string) {
		d := map[string]any{"qq": qq}
		if name != "" {
			d["name"] = name
		}
		segs = append(segs, Segment{Type: "at", Data: d})
		raw.WriteString("[CQ:at,qq=")
		raw.WriteString(qq)
		if name != "" {
			raw.WriteString(",name=")
			raw.WriteString(cqParamEscape(name))
		}
		raw.WriteString("]")
	}
	last := 0
	for _, loc := range atOpenIDRE.FindAllStringIndex(content, -1) {
		appendText(content[last:loc[0]])
		id := mentionID(content[loc[0]:loc[1]])
		qq, name := c.resolveMention(id, byID)
		appendAt(qq, name)
		last = loc[1]
	}
	appendText(content[last:])
	return segs, raw.String()
}

// groupOpenIDOf 取群 openid，优先 GroupOpenID，回退兼容旧字段 GroupID
func groupOpenIDOf(data *dto.Message) string {
	if data.GroupOpenID != "" {
		return data.GroupOpenID
	}
	return data.GroupID
}

// userOpenIDOf 取发送者 openid，优先 Author.ID，回退 Author.MemberOpenID
func userOpenIDOf(data *dto.Message) string {
	if data.Author == nil {
		return ""
	}
	if data.Author.ID != "" {
		return data.Author.ID
	}
	return data.Author.MemberOpenID
}

// unionOpenIDOf 取发送者跨 AppID 关联标识 union_openid（需向平台申请配置后才会下发），无则空
func unionOpenIDOf(data *dto.Message) string {
	if data == nil || data.Author == nil {
		return ""
	}
	return data.Author.UnionOpenID
}

// addUnionOpenID 若 union_openid 非空，则写入事件级与 sender 级字段（存在才写入，避免污染无该字段的事件）
func addUnionOpenID(ev map[string]any, unionOpenID string) {
	if unionOpenID == "" {
		return
	}
	ev["union_openid"] = unionOpenID
	if sender, ok := ev["sender"].(map[string]any); ok {
		sender["union_openid"] = unionOpenID
	}
}

// buildSegments 由 QQ 消息构造 OneBot message 段数组（主格式）与 raw_message（CQ 兜底）。
// 正文里的 <@openid> 按 mention_mode 处理：strip 全删、raw 原样、at 切成 at 段。
func (c *Converter) buildSegments(data *dto.Message) (Message, string) {
	segs := Message{}
	var raw strings.Builder
	content := ""
	if data != nil {
		content = data.Content
	}

	switch c.mentionMode {
	case "raw":
		if content != "" {
			segs = append(segs, Segment{Type: "text", Data: map[string]any{"text": content}})
			raw.WriteString(cqEscape(content))
		}
	case "at":
		atSegs, atRaw := c.splitMentions(data, content)
		segs = append(segs, atSegs...)
		raw.WriteString(atRaw)
	default: // strip
		if text := cleanMentionMarkup(content); text != "" {
			segs = append(segs, Segment{Type: "text", Data: map[string]any{"text": text}})
			raw.WriteString(cqEscape(text))
		}
	}

	if data == nil {
		return segs, raw.String()
	}

	for _, att := range data.Attachments {
		if att == nil || att.URL == "" {
			continue
		}
		url := att.URL
		if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
			url = "https://" + url
		}
		typ := "image"
		switch {
		case att.ContentType == "", strings.HasPrefix(att.ContentType, "image"):
			typ = "image"
		case strings.HasPrefix(att.ContentType, "video"):
			typ = "video"
		case strings.HasPrefix(att.ContentType, "voice"), strings.HasPrefix(att.ContentType, "audio"):
			typ = "record"
		default:
			// application/* 等文档类附件：作为文件段，避免误标为 image
			typ = "file"
		}
		if typ == "image" {
			// 与 Gensokyo 对齐：file=<md5>.image, subType=0, url=真实链接
			file := ImageFileID(att.FileName)
			imgData := map[string]any{
				"file":    file,
				"subType": "0",
				"url":     url,
			}
			// 透传 QQ 下发的原始文件名，下游可作为素材上传 name / 按名查询素材
			if att.FileName != "" {
				imgData["file_name"] = att.FileName
			}
			// 透传图片宽高，便于下游（如 markdown 图片 #宽px #高px）按比例展示
			if att.Width > 0 {
				imgData["width"] = att.Width
			}
			if att.Height > 0 {
				imgData["height"] = att.Height
			}
			segs = append(segs, Segment{Type: "image", Data: imgData})
			raw.WriteString("[CQ:image,file=")
			raw.WriteString(cqEscape(file))
			raw.WriteString(",url=")
			raw.WriteString(cqEscape(url))
			raw.WriteString("]")
		} else if typ == "file" {
			fileData := map[string]any{"url": url, "file": url}
			if att.FileName != "" {
				fileData["name"] = att.FileName
			}
			if att.Size > 0 {
				fileData["file_size"] = att.Size
			}
			segs = append(segs, Segment{Type: "file", Data: fileData})
			raw.WriteString("[CQ:file,file=")
			raw.WriteString(cqEscape(url))
			if att.FileName != "" {
				raw.WriteString(",name=")
				raw.WriteString(cqEscape(att.FileName))
			}
			raw.WriteString("]")
		} else {
			segData := map[string]any{"url": url, "file": url}
			if typ == "record" {
				// 官方另给了转好的 WAV 地址和语音识别文字，原样透传（字段名同官方）
				if wav := att.VoiceWavURL; wav != "" {
					if !strings.HasPrefix(wav, "http://") && !strings.HasPrefix(wav, "https://") {
						wav = "https://" + wav
					}
					segData["voice_wav_url"] = wav
				}
				if att.AsrReferText != "" {
					segData["asr_refer_text"] = att.AsrReferText
				}
			}
			segs = append(segs, Segment{Type: typ, Data: segData})
			raw.WriteString("[CQ:")
			raw.WriteString(typ)
			raw.WriteString(",file=")
			raw.WriteString(cqEscape(url))
			raw.WriteString("]")
		}
	}

	// 卡片消息：官方在 content 里另写了一段「[卡片消息] …」文字（上面已作为文字段保留），
	// 这里再给一个 OneBot 标准的 json 段（同 NapCat / go-cqhttp），data 是卡片原始 JSON
	if ark := arkDataOf(data); ark != nil {
		segs = append(segs, Segment{Type: "json", Data: map[string]any{"data": string(ark)}})
		raw.WriteString("[CQ:json,data=")
		raw.WriteString(cqParamEscape(string(ark))) // JSON 里有逗号，要按参数值转义
		raw.WriteString("]")
	}

	return segs, raw.String()
}

// arkDataOf 消息里的卡片数据（ark_data），没有时返回 nil
func arkDataOf(data *dto.Message) json.RawMessage {
	if data == nil {
		return nil
	}
	ark := bytes.TrimSpace(data.ArkData)
	if len(ark) == 0 || ark[0] != '{' {
		return nil
	}
	return json.RawMessage(ark)
}

// arkBrief 卡片的一行说明（日志用）：卡片名 · 标题
func arkBrief(ark json.RawMessage) string {
	var a struct {
		Prompt  string         `json:"prompt"`
		ArkType string         `json:"ark_type"`
		ArkName string         `json:"ark_name"`
		Fields  map[string]any `json:"fields"`
	}
	if json.Unmarshal(ark, &a) != nil {
		return "卡片"
	}
	name := a.ArkName
	if name == "" {
		name = a.ArkType
	}
	title, _ := a.Fields["title"].(string)
	if title == "" {
		title = a.Prompt
	}
	if name == "" {
		name = "卡片"
	}
	if title == "" {
		return name
	}
	return name + " · " + clip(title, 60)
}

// refIdxFromScene 从 message_scene.ext 提取 msg_idx 的引用索引令牌（REFIDX_...）。
// 群/单聊的 message_reference 必须用它渲染「引用」气泡，而非 ROBOT1.0_ 消息 id。
func refIdxFromScene(data *dto.Message) string {
	if data == nil {
		return ""
	}
	for _, ext := range data.MessageScene.Ext {
		if v, ok := strings.CutPrefix(ext, "msg_idx="); ok {
			return v
		}
	}
	return ""
}

// Group 处理群 @ 消息（GROUP_AT_MESSAGE_CREATE）
func (c *Converter) Group(data *dto.Message) {
	if data == nil || userOpenIDOf(data) == "" {
		return
	}
	if c.markSeen(data.ID) {
		return
	}
	stats.RecordReceived()
	groupOpenID := groupOpenIDOf(data)
	if groupOpenID == "" {
		return
	}
	userOpenID := userOpenIDOf(data)
	groupID := c.ids.ID(groupOpenID)
	userID := c.ids.ID(userOpenID)

	c.ids.StoreLazyGroup(groupOpenID, userOpenID, data.ID)
	msgID := c.ids.AllocMsgID(idmap.MsgMeta{
		MsgID:       data.ID,
		RefIdx:      refIdxFromScene(data),
		GroupOpenID: groupOpenID,
		UserOpenID:  userOpenID,
		Scene:       idmap.SceneGroup,
		Time:        time.Now(),
	})

	segs, raw := c.buildSegments(data)
	c.pushGroupMessage(data, groupOpenID, userOpenID, groupID, userID, msgID, segs, raw)
}

// GroupAll 处理群全量消息（GROUP_MESSAGE_CREATE，需群主开启"获取群内全部消息"）
func (c *Converter) GroupAll(data *dto.Message) {
	if data == nil || userOpenIDOf(data) == "" {
		return
	}
	if c.markSeen(data.ID) {
		return
	}
	stats.RecordReceived()
	groupOpenID := groupOpenIDOf(data)
	if groupOpenID == "" {
		return
	}
	userOpenID := userOpenIDOf(data)
	groupID := c.ids.ID(groupOpenID)
	userID := c.ids.ID(userOpenID)

	c.ids.StoreLazyGroup(groupOpenID, userOpenID, data.ID)
	msgID := c.ids.AllocMsgID(idmap.MsgMeta{
		MsgID:       data.ID,
		RefIdx:      refIdxFromScene(data),
		GroupOpenID: groupOpenID,
		UserOpenID:  userOpenID,
		Scene:       idmap.SceneGroup,
		Time:        time.Now(),
	})

	segs, raw := c.buildSegments(data)
	c.pushGroupMessage(data, groupOpenID, userOpenID, groupID, userID, msgID, segs, raw)
}

// pushGroupMessage 组装群 message 事件、写入 get_msg 缓存、推送下游并打印收消息日志块
// roleOf 返回真实群成员角色，未知/空回退 member
func roleOf(data *dto.Message) string {
	if data == nil || data.Author == nil {
		return "member"
	}
	switch data.Author.MemberRole {
	case "owner", "admin":
		return data.Author.MemberRole
	default:
		return "member"
	}
}

// pushGroupMessage 组装群消息事件（含合并转发、引用、发送者信息等）并推送给下游，同时登记被动回复凭证与 get_msg 缓存
func (c *Converter) pushGroupMessage(data *dto.Message, groupOpenID, userOpenID string, groupID, userID, msgID int64, segs Message, raw string) {
	if c.developerOpenID != "" && userOpenID == c.developerOpenID {
		role := roleOf(data)
		c.ids.SetGroupBoost(groupOpenID, role == "owner" || role == "admin")
	}
	// 102 聊天记录 / 103 最近十条：统一解析为 OneBot forward 段
	var fwdTitle string
	var fwdNodes []map[string]any
	if summary, ok := forwardSummaryOf(data); ok {
		title, blocks := parseForwardSummary(summary)
		if len(blocks) > 0 {
			fwdTitle = title
			fwdNodes = buildForwardNodes(blocks, eventUnix(data))
			fwdID := data.ID
			if c.caller != nil {
				c.caller.CacheForward(fwdID, fwdNodes)
			}
			fwdSeg := Segment{Type: "forward", Data: map[string]any{
				"id":      fwdID,
				"content": fwdNodes,
			}}
			fwdCQ := "[CQ:forward,id=" + cqEscape(fwdID) + "]"
			if len(data.MsgElements) > 0 {
				// 103 最近十条：content 是用户 @ 命令文本，msg_elements 才是附带上下文。
				// 保留原文本段（命令仍可匹配），把 forward 追加在末尾。
				segs = append(segs, fwdSeg)
				if raw != "" {
					raw += fwdCQ
				} else {
					raw = fwdCQ
				}
			} else {
				// 102 全量聊天记录：content 本身就是整份记录，替换为单个 forward 段。
				segs = Message{fwdSeg}
				raw = fwdCQ
				if fwdTitle != "" {
					raw = "[" + fwdTitle + "]" + raw
				}
			}
		}
	}

	ev := map[string]any{
		"post_type":       "message",
		"message_type":    "group",
		"sub_type":        "normal",
		"time":            time.Now().Unix(),
		"self_id":         c.selfID(),
		"group_id":        groupID,
		"user_id":         userID,
		"message_id":      msgID,
		"raw_message":     raw,
		"font":            0,
		"message":         c.messageField(segs, raw),
		"user_openid":     userOpenID,
		"group_openid":    groupOpenID,
		"qq_msg_id":       data.ID,
		"qq_message_type": data.QQMessageType,
		"msg_elements":    data.MsgElements,
		"msg_scene_ext":   data.MessageScene.Ext,
		"sender": map[string]any{
			"user_id":  userID,
			"nickname": nick(data),
			"card":     memberNick(data),
			"sex":      "unknown",
			"age":      0,
			"area":     "",
			"level":    "",
			"title":    "",
			"role":     roleOf(data),
			"avatar":   avatarOf(data),
			"bot":      isBotAuthor(data),
		},
	}
	addUnionOpenID(ev, unionOpenIDOf(data))
	if ark := arkDataOf(data); ark != nil {
		ev["ark_data"] = ark // 卡片原始数据（对象），同官方事件字段
	}
	if rm := c.parseRecentMessages(data.MsgElements); len(rm) > 0 {
		ev["recent_messages"] = rm
	}
	// 102 无 msg_elements 时，也把分块结果挂到 recent_messages，便于下游统一消费
	if len(fwdNodes) > 0 && ev["recent_messages"] == nil {
		rm := make([]map[string]any, 0, len(fwdNodes))
		for i, n := range fwdNodes {
			dataMap, _ := n["data"].(map[string]any)
			sender, _ := dataMap["nickname"].(string)
			content := ""
			if segs, ok := dataMap["content"].(Message); ok {
				for _, s := range segs {
					if s.Type == "text" {
						if t, ok := s.Data["text"].(string); ok {
							content += t
						}
					}
				}
			}
			rm = append(rm, map[string]any{
				"index":   i + 1,
				"sender":  sender,
				"content": content,
				"message": dataMap["content"],
			})
		}
		ev["recent_messages"] = rm
	}
	if fwdTitle != "" {
		ev["forward_title"] = fwdTitle
	}
	for k, v := range c.messageCQField(raw) {
		ev[k] = v
	}
	c.cacheForGetMsg(msgID, ev)
	delivered, fellBack := c.pushFallback(ev, idmap.SceneGroup, groupOpenID, "", data.ID)
	c.logRecvMessage("群", groupID, data, segs, msgID, delivered, fellBack)
}

// cacheForGetMsg 把已构造的消息事件快照写入内存缓存（供 get_msg 取回，仅内存）
func (c *Converter) cacheForGetMsg(msgID int64, ev map[string]any) {
	if c.caller == nil || msgID == 0 {
		return
	}
	snap := map[string]any{
		"time":         ev["time"],
		"message_type": ev["message_type"],
		"message_id":   ev["message_id"],
		"real_id":      ev["message_id"],
		"sender":       ev["sender"],
		"message":      ev["message"],
		"raw_message":  ev["raw_message"],
		"user_id":      ev["user_id"],
		"user_openid":  ev["user_openid"],
		"qq_msg_id":    ev["qq_msg_id"],
	}
	if gid, ok := ev["group_id"]; ok {
		snap["group_id"] = gid
	}
	if goid, ok := ev["group_openid"]; ok {
		snap["group_openid"] = goid
	}
	if mcq, ok := ev["message_cq"]; ok {
		snap["message_cq"] = mcq
	}
	c.caller.CacheMsg(msgID, snap)
}

// C2C 处理单聊消息
func (c *Converter) C2C(data *dto.Message) {
	if data == nil || data.Author == nil {
		return
	}
	stats.RecordReceived()
	userOpenID := data.Author.ID
	userID := c.ids.ID(userOpenID)

	c.ids.StoreLazyC2C(userOpenID, data.ID)
	msgID := c.ids.AllocMsgID(idmap.MsgMeta{
		MsgID:      data.ID,
		RefIdx:     refIdxFromScene(data),
		UserOpenID: userOpenID,
		Scene:      idmap.SceneC2C,
		Time:       time.Now(),
	})

	segs, raw := c.buildSegments(data)
	ev := map[string]any{
		"post_type":       "message",
		"message_type":    "private",
		"sub_type":        "friend",
		"time":            time.Now().Unix(),
		"self_id":         c.selfID(),
		"user_id":         userID,
		"message_id":      msgID,
		"raw_message":     raw,
		"font":            0,
		"message":         c.messageField(segs, raw),
		"user_openid":     userOpenID,
		"qq_msg_id":       data.ID,
		"qq_message_type": data.QQMessageType,
		"msg_elements":    data.MsgElements,
		"msg_scene_ext":   data.MessageScene.Ext,
		"sender": map[string]any{
			"user_id":  userID,
			"nickname": nick(data),
			"sex":      "unknown",
			"age":      0,
			"avatar":   avatarOf(data),
			"bot":      isBotAuthor(data),
		},
	}
	addUnionOpenID(ev, unionOpenIDOf(data))
	if ark := arkDataOf(data); ark != nil {
		ev["ark_data"] = ark // 卡片原始数据（对象），同官方事件字段
	}
	for k, v := range c.messageCQField(raw) {
		ev[k] = v
	}
	c.cacheForGetMsg(msgID, ev)
	delivered, fellBack := c.pushFallback(ev, idmap.SceneC2C, "", userOpenID, data.ID)
	c.logRecvMessage("私聊", userID, data, segs, msgID, delivered, fellBack)
}

// pushFallback 推送事件；若所有下游投递数为 0 且配置了兜底文本，则直接被动回复 QQ。
// 返回投递成功的下游数，以及是否触发了兜底回发。
func (c *Converter) pushFallback(ev map[string]any, scene idmap.Scene, groupOpenID, userOpenID, msgID string) (delivered int, fellBack bool) {
	b, err := json.Marshal(ev)
	if err != nil {
		return 0, false
	}
	delivered = c.bus.PushRaw(b)
	if delivered > 0 || c.downtime == "" || c.caller == nil {
		return delivered, false
	}
	sender := c.caller.getSender()
	if sender == nil {
		return delivered, false
	}
	out := &OutMessage{MsgID: msgID, Parts: []MessagePart{{Kind: PartText, Text: c.downtime}}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if scene == idmap.SceneGroup {
		_, _, _ = sender.SendGroup(ctx, groupOpenID, out)
	} else {
		_, _, _ = sender.SendC2C(ctx, userOpenID, out)
	}
	return delivered, true
}

// pushNotice 序列化并推送一个管理类 notice 事件（不走被动回复/兜底）
func (c *Converter) pushNotice(ev map[string]any) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	delivered := c.bus.PushRaw(b)
	c.logNotice(ev, delivered)
}

// logRecvMessage 渲染一条"收消息"边框块
func (c *Converter) logRecvMessage(scene string, sceneID int64, data *dto.Message, segs Message, msgID int64, delivered int, fellBack bool) {
	title := "收消息 · " + scene + " " + strconv.FormatInt(sceneID, 10)
	if n := nick(data); n != "" {
		title += " · " + n
	}
	blk := prettylog.New(title, prettylog.ToneRecv)
	if content := strings.TrimSpace(data.Content); content != "" {
		blk.Row("内容", clip(content, 100))
	}
	blk.Row("段", segTypes(segs))
	if ark := arkDataOf(data); ark != nil {
		blk.Row("卡片", arkBrief(ark))
	}
	if data.QQMessageType != 0 || len(data.MsgElements) > 0 {
		nBlocks := 0
		if summary, ok := forwardSummaryOf(data); ok {
			_, blocks := parseForwardSummary(summary)
			nBlocks = len(blocks)
		}
		blk.Row("QQ类型", fmt.Sprintf("%d  msg_elements×%d  forward×%d",
			data.QQMessageType, len(data.MsgElements), nBlocks))
	}
	blk.Row("msgid", fmt.Sprintf("%d  %s", msgID, prettylog.Dim("QQ "+midEllipsis(data.ID, 14, 8))))
	if fellBack {
		blk.Row("推送", prettylog.Warn(fmt.Sprintf("下游全断，已兜底回发 (×%d)", delivered)))
	} else {
		blk.Row("推送", prettylog.Dim(fmt.Sprintf("下游 ×%d", delivered)))
	}
	blk.Emit()
}

// logNotice 渲染一条"通知事件"边框块（仅 post_type=notice 时）
func (c *Converter) logNotice(ev map[string]any, delivered int) {
	if ev["post_type"] != "notice" {
		return
	}
	nt, _ := ev["notice_type"].(string)
	blk := prettylog.New("通知 · "+nt, prettylog.ToneNotice)
	if v, ok := ev["group_id"]; ok {
		blk.Row("群", fmt.Sprintf("%v", v))
	}
	if v, ok := ev["user_id"]; ok {
		blk.Row("用户", fmt.Sprintf("%v", v))
	}
	if v, ok := ev["operator_id"]; ok {
		blk.Row("操作者", fmt.Sprintf("%v", v))
	}
	blk.Row("推送", prettylog.Dim(fmt.Sprintf("下游 ×%d", delivered)))
	blk.Emit()
}

// segTypes 汇总消息段类型列表，如 "at, text, image"
func segTypes(segs Message) string {
	if len(segs) == 0 {
		return "(空)"
	}
	parts := make([]string, 0, len(segs))
	for _, s := range segs {
		parts = append(parts, s.Type)
	}
	return strings.Join(parts, ", ")
}

// midEllipsis 保留首尾、中段省略，便于展示很长的 QQ msg_id
func midEllipsis(s string, head, tail int) string {
	rs := []rune(s)
	if len(rs) <= head+tail+1 {
		return s
	}
	return string(rs[:head]) + "…" + string(rs[len(rs)-tail:])
}

// clip 截断到 n 个字符，超出加省略号
func clip(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}

// tsToUnix 把 QQ 事件里的 timestamp（可能为 number/string/nil）转成秒级 unix，缺省取当前时间
func tsToUnix(v any) int64 {
	switch t := v.(type) {
	case nil:
		return time.Now().Unix()
	case float64:
		return int64(t)
	case int64:
		return t
	case int:
		return int64(t)
	case uint64:
		return int64(t)
	case dto.FlexInt64:
		if t > 0 {
			return int64(t)
		}
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return n
		}
	case string:
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return n
		}
	}
	return time.Now().Unix()
}

// GroupAddRobot 群添加机器人 -> notice/group_increase
func (c *Converter) GroupAddRobot(data *dto.WSGroupRobotData) {
	if data == nil {
		return
	}
	// 官方允许用 GROUP_ADD_ROBOT 的外层事件 id 作被动 event_id 回复（如进群欢迎语）
	c.ids.StoreLazyGroupEvent(data.GroupOpenID, data.OpMemberOpenID, data.EventID)
	c.pushNotice(map[string]any{
		"post_type":       "notice",
		"notice_type":     "group_increase",
		"sub_type":        "invite",
		"time":            tsToUnix(data.Timestamp),
		"self_id":         c.selfID(),
		"group_id":        c.ids.ID(data.GroupOpenID),
		"group_openid":    data.GroupOpenID,
		"operator_id":     c.ids.ID(data.OpMemberOpenID),
		"operator_openid": data.OpMemberOpenID,
		"user_id":         c.selfID(),
	})
}

// GroupDelRobot 群删除机器人 -> notice/group_decrease
func (c *Converter) GroupDelRobot(data *dto.WSGroupRobotData) {
	if data == nil {
		return
	}
	c.pushNotice(map[string]any{
		"post_type":       "notice",
		"notice_type":     "group_decrease",
		"sub_type":        "kick_me",
		"time":            tsToUnix(data.Timestamp),
		"self_id":         c.selfID(),
		"group_id":        c.ids.ID(data.GroupOpenID),
		"group_openid":    data.GroupOpenID,
		"operator_id":     c.ids.ID(data.OpMemberOpenID),
		"operator_openid": data.OpMemberOpenID,
		"user_id":         c.selfID(),
	})
}

// GroupMemberAdd 群成员加入 -> notice/group_increase
func (c *Converter) GroupMemberAdd(data *dto.WSGroupMemberData) {
	if data == nil || data.MemberOpenID == "" {
		return
	}
	userID := c.ids.ID(data.MemberOpenID)
	opOpenID := data.OpMemberOpenID
	if opOpenID == "" {
		opOpenID = data.MemberOpenID
	}
	c.pushNotice(map[string]any{
		"post_type":       "notice",
		"notice_type":     "group_increase",
		"sub_type":        "approve",
		"time":            tsToUnix(data.Timestamp),
		"self_id":         c.selfID(),
		"group_id":        c.ids.ID(data.GroupOpenID),
		"group_openid":    data.GroupOpenID,
		"user_id":         userID,
		"user_openid":     data.MemberOpenID,
		"operator_id":     c.ids.ID(opOpenID),
		"operator_openid": opOpenID,
	})
}

// GroupMemberRemove 群成员退出 -> notice/group_decrease
func (c *Converter) GroupMemberRemove(data *dto.WSGroupMemberData) {
	if data == nil || data.MemberOpenID == "" {
		return
	}
	userID := c.ids.ID(data.MemberOpenID)
	opOpenID := data.OpMemberOpenID
	if opOpenID == "" {
		opOpenID = data.MemberOpenID
	}
	c.pushNotice(map[string]any{
		"post_type":       "notice",
		"notice_type":     "group_decrease",
		"sub_type":        "leave",
		"time":            tsToUnix(data.Timestamp),
		"self_id":         c.selfID(),
		"group_id":        c.ids.ID(data.GroupOpenID),
		"group_openid":    data.GroupOpenID,
		"user_id":         userID,
		"user_openid":     data.MemberOpenID,
		"operator_id":     c.ids.ID(opOpenID),
		"operator_openid": opOpenID,
	})
}

// GroupMsgReject 群关闭主动消息推送 -> notice/group_msg_reject（自定义）
func (c *Converter) GroupMsgReject(data *dto.WSGroupRobotData) {
	if data == nil {
		return
	}
	opID := c.ids.ID(data.OpMemberOpenID)
	c.pushNotice(map[string]any{
		"post_type":       "notice",
		"notice_type":     "group_msg_reject",
		"time":            tsToUnix(data.Timestamp),
		"self_id":         c.selfID(),
		"group_id":        c.ids.ID(data.GroupOpenID),
		"group_openid":    data.GroupOpenID,
		"operator_id":     opID,
		"operator_openid": data.OpMemberOpenID,
		"user_id":         opID,
		"user_openid":     data.OpMemberOpenID,
	})
}

// GroupMsgReceive 群开启主动消息推送 -> notice/group_msg_receive（自定义）
func (c *Converter) GroupMsgReceive(data *dto.WSGroupRobotData) {
	if data == nil {
		return
	}
	// 官方允许用 GROUP_MSG_RECEIVE 的外层事件 id 作被动 event_id 回复
	c.ids.StoreLazyGroupEvent(data.GroupOpenID, data.OpMemberOpenID, data.EventID)
	opID := c.ids.ID(data.OpMemberOpenID)
	c.pushNotice(map[string]any{
		"post_type":       "notice",
		"notice_type":     "group_msg_receive",
		"time":            tsToUnix(data.Timestamp),
		"self_id":         c.selfID(),
		"group_id":        c.ids.ID(data.GroupOpenID),
		"group_openid":    data.GroupOpenID,
		"operator_id":     opID,
		"operator_openid": data.OpMemberOpenID,
		"user_id":         opID,
		"user_openid":     data.OpMemberOpenID,
	})
}

// GroupJoinRequest 用户申请加群 -> request/group（需机器人为群管理员）
func (c *Converter) GroupJoinRequest(data *dto.WSGroupJoinRequestData) {
	if data == nil || data.JoinRequestID == "" || data.MemberOpenID == "" {
		return
	}
	subType := "add"
	if data.ApplySource == "invited" {
		subType = "invite"
	}
	comment := ""
	if data.VerifyInfo != nil {
		comment = data.VerifyInfo.VerifyMessage
	}
	flag := data.JoinRequestID
	c.ids.PutJoinRequest(flag, idmap.JoinRequestMeta{
		GroupOpenID:   data.GroupOpenID,
		MemberOpenID:  data.MemberOpenID,
		JoinRequestID: data.JoinRequestID,
	})
	ev := map[string]any{
		"post_type":       "request",
		"request_type":    "group",
		"sub_type":        subType,
		"time":            time.Now().Unix(),
		"self_id":         c.selfID(),
		"group_id":        c.ids.ID(data.GroupOpenID),
		"group_openid":    data.GroupOpenID,
		"user_id":         c.ids.ID(data.MemberOpenID),
		"user_openid":     data.MemberOpenID,
		"comment":         comment,
		"flag":            flag,
		"username":        data.Username,
		"apply_source":    data.ApplySource,
		"join_request_id": data.JoinRequestID,
	}
	if data.InvitedBy != "" {
		ev["invited_by"] = data.InvitedBy
		ev["invited_by_id"] = c.ids.ID(data.InvitedBy)
	}
	if data.UnionOpenID != "" {
		ev["union_openid"] = data.UnionOpenID
	}
	if data.AutoApproved != nil && data.AutoApproved.StrategyID != "" {
		ev["auto_approved"] = true
		ev["strategy_id"] = data.AutoApproved.StrategyID
	}
	c.pushNotice(ev)
}

// FriendAdd 用户添加机器人为好友 -> notice/friend_add（标准）
func (c *Converter) FriendAdd(data *dto.WSC2CFriendData) {
	if data == nil {
		return
	}
	// 官方允许用 FRIEND_ADD 的外层事件 id 作被动 event_id 回复（如加好友欢迎语）
	c.ids.StoreLazyC2CEvent(data.OpenID, data.EventID)
	ev := map[string]any{
		"post_type":   "notice",
		"notice_type": "friend_add",
		"time":        tsToUnix(data.Timestamp),
		"self_id":     c.selfID(),
		"user_id":     c.ids.ID(data.OpenID),
		"user_openid": data.OpenID,
		"scene":       int64(data.Scene),
		"scene_param": data.SceneParam,
		"short_code":  data.ShortCode,
	}
	addUnionOpenID(ev, (*dto.C2CFriendData)(data).UnionOpenIDOf())
	c.pushNotice(ev)
}

// FriendDel 用户删除机器人好友 -> notice/friend_decrease（自定义）
func (c *Converter) FriendDel(data *dto.WSC2CFriendData) {
	if data == nil {
		return
	}
	ev := map[string]any{
		"post_type":   "notice",
		"notice_type": "friend_decrease",
		"time":        tsToUnix(data.Timestamp),
		"self_id":     c.selfID(),
		"user_id":     c.ids.ID(data.OpenID),
		"user_openid": data.OpenID,
	}
	addUnionOpenID(ev, (*dto.C2CFriendData)(data).UnionOpenIDOf())
	c.pushNotice(ev)
}

// C2CMsgReject 用户关闭 C2C 主动消息推送 -> notice/c2c_msg_reject（自定义）
func (c *Converter) C2CMsgReject(data *dto.WSC2CManageData) {
	if data == nil {
		return
	}
	ts := tsToUnix(data.Timestamp)
	c.ids.PutC2CMsgState(data.OpenID, false, ts)
	c.pushNotice(map[string]any{
		"post_type":   "notice",
		"notice_type": "c2c_msg_reject",
		"time":        ts,
		"self_id":     c.selfID(),
		"user_id":     c.ids.ID(data.OpenID),
		"user_openid": data.OpenID,
	})
}

// interactionSubType 按互动数据类型给出 OneBot notice 的 sub_type
func interactionSubType(t uint32) string {
	switch t {
	case 9:
		return "chat_search"
	case 11:
		return "inline_keyboard"
	case 12:
		return "callback_command"
	case 13:
		return "message_feedback"
	case 14:
		return "clear_session"
	default:
		return "other"
	}
}

// fnvHash 对字符串做 FNV64a 正整数哈希（用于合成互动 message_id）
func fnvHash(s string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return int64(h.Sum64() & 0x7FFFFFFFFFFFFFFF)
}

// Interaction 处理按钮回调/互动事件：存被动 event_id 凭证，并推 notice(interaction) + message 两类事件
func (c *Converter) Interaction(data *dto.WSInteractionData) {
	if data == nil {
		return
	}
	stats.RecordReceived()

	var buttonID, buttonData string
	var dataType uint32
	if data.Data != nil {
		dataType = uint32(data.Data.Type)
		if len(data.Data.Resolved) > 0 {
			var r struct {
				ButtonID   string `json:"button_id"`
				ButtonData string `json:"button_data"`
			}
			if err := json.Unmarshal(data.Data.Resolved, &r); err == nil {
				buttonID = r.ButtonID
				buttonData = r.ButtonData
			}
		}
	}

	isGroup := data.ChatType == 1 || data.Scene == "group"
	groupOpenID := data.GroupOpenID
	userOpenID := data.UserOpenID
	if userOpenID == "" {
		userOpenID = data.GroupMemberOpenID
	}
	userID := c.ids.ID(userOpenID)
	ts := tsToUnix(data.Timestamp)

	// 把外层 payload 的 event_id 作为被动 event_id 凭证存入 lazy 池，供后续回复走被动。
	// 注意：内层 data.ID（互动 id）仅用于 PUT /interactions 回执，不能当 event_id 发消息，
	// 否则 QQ 会返回 40034025「请求参数event_id无效」。缺失时回退到 data.ID 以兼容旧行为。
	passiveEventID := data.EventID
	if passiveEventID == "" {
		passiveEventID = data.ID
	}
	if isGroup {
		c.ids.StoreLazyGroupEvent(groupOpenID, userOpenID, passiveEventID)
	} else {
		c.ids.StoreLazyC2CEvent(userOpenID, passiveEventID)
	}

	notice := map[string]any{
		"post_type":      "notice",
		"notice_type":    "interaction",
		"sub_type":       interactionSubType(dataType),
		"time":           ts,
		"self_id":        c.selfID(),
		"user_id":        userID,
		"user_openid":    userOpenID,
		"chat_type":      data.ChatType,
		"interaction_id": data.ID,
		"data_type":      dataType,
		"button_id":      buttonID,
		"button_data":    buttonData,
	}

	segs := Message{{Type: "text", Data: map[string]any{"text": buttonData}}}
	msg := map[string]any{
		"post_type":      "message",
		"time":           ts,
		"self_id":        c.selfID(),
		"user_id":        userID,
		"user_openid":    userOpenID,
		"message_id":     fnvHash(data.ID),
		"raw_message":    buttonData,
		"font":           0,
		"interaction_id": data.ID,
		"message":        c.messageField(segs, buttonData),
		"sender":         map[string]any{"user_id": userID},
	}

	if isGroup {
		groupID := c.ids.ID(groupOpenID)
		notice["group_id"] = groupID
		notice["group_openid"] = groupOpenID
		msg["message_type"] = "group"
		msg["sub_type"] = "normal"
		msg["group_id"] = groupID
		msg["group_openid"] = groupOpenID
	} else {
		msg["message_type"] = "private"
		msg["sub_type"] = "friend"
	}
	for k, v := range c.messageCQField(buttonData) {
		msg[k] = v
	}

	c.pushNotice(notice)
	c.pushNotice(msg)
}

// C2CMsgReceive 用户开启 C2C 主动消息推送 -> notice/c2c_msg_receive（自定义）
func (c *Converter) C2CMsgReceive(data *dto.WSC2CManageData) {
	if data == nil {
		return
	}
	ts := tsToUnix(data.Timestamp)
	c.ids.PutC2CMsgState(data.OpenID, true, ts)
	// 官方允许用 C2C_MSG_RECEIVE 的外层事件 id 作被动 event_id 回复
	c.ids.StoreLazyC2CEvent(data.OpenID, data.EventID)
	c.pushNotice(map[string]any{
		"post_type":   "notice",
		"notice_type": "c2c_msg_receive",
		"time":        ts,
		"self_id":     c.selfID(),
		"user_id":     c.ids.ID(data.OpenID),
		"user_openid": data.OpenID,
	})
}
