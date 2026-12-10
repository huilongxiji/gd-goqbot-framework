package onebot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"goqbot/internal/botgo/dto"
	"goqbot/internal/botgo/dto/keyboard"
	"goqbot/internal/botgo/errs"

	"goqbot/internal/filelog"
	"goqbot/internal/idmap"
	"goqbot/internal/plugins"
	"goqbot/internal/prettylog"
	"goqbot/internal/stats"
)

// msgCacheLimit get_msg 内存缓存的最大条数，超出按 FIFO 淘汰最早的
const msgCacheLimit = 10000

// RetNoPassive 发送时带 passive_only=true 但当前没有可用的被动凭证（reply 命中的入站 msg_id / lazy 窗口内凭证）。
// 此时不降级为主动消息，直接返回该码，交由下游自行决定是否改走 send_*_active_msg。
const RetNoPassive = 1460

// fwdCacheLimit get_forward_msg 内存缓存的最大条数，超出按 FIFO 淘汰最早的
const fwdCacheLimit = 1000

// Caller OneBot v11 API 动作调用器
type Caller struct {
	mu             sync.RWMutex     // 保护下列可在运行期被注入/更新的字段
	selfID         int64            // 上报用 self_id
	appID          string           // 机器人 AppID，昵称缺省时作回退
	nickname       string           // READY 后写入的真实机器人用户名
	appName        string           // get_version_info 用程序名
	appVersion     string           // get_version_info 用版本号
	sender         MessageSender    // QQ 发送通道，由 qq.Client 注入
	gateway        GatewayQuerier   // /gateway/bot 查询器，由 qq.Client 注入
	debug          bool             // true=打印收到的动作日志
	cqInText       bool             // true=文字段里的 [CQ:...] 也按 CQ 码转换（onebot.parse_cq_in_text）
	plugins        *plugins.Manager // 插件宿主，由 main 注入；未注入时插件动作返回不可用
	ready          func() bool      // QQ 连接是否已就绪，由 main 注入；get_status 用
	protectedPaths []string         // 禁止作为本地富媒体文件读取的敏感文件或目录（绝对路径）

	ids *idmap.Store // openid<->数字 id 映射，用于动作里的 id 反查

	// get_msg 内存缓存（仅内存，不持久化）：message_id -> 事件快照。
	// 存成紧凑的 JSON（比 map 省好几倍内存），内联的 base64:// 文件内容省略掉
	cacheMu    sync.RWMutex
	msgCache   map[int64][]byte
	cacheOrder []int64 // 插入顺序，用于上限淘汰

	// get_forward_msg 内存缓存：forward id (QQ msg_id) -> node 数组的 JSON
	fwdCache map[string][]byte
	fwdOrder []string
}

// NewCaller 创建 API 调用器
func NewCaller(selfID int64, appID string, ids *idmap.Store, debug bool, appName, appVersion string) *Caller {
	return &Caller{
		selfID:     selfID,
		appID:      appID,
		appName:    appName,
		appVersion: appVersion,
		ids:        ids,
		debug:      debug,
		msgCache:   make(map[int64][]byte),
		fwdCache:   make(map[string][]byte),
	}
}

// SetParseCQInText 设置是否把文字段里的 [CQ:...] 也按 CQ 码转换（默认关闭）
func (c *Caller) SetParseCQInText(on bool) {
	c.mu.Lock()
	c.cqInText = on
	c.mu.Unlock()
}

// SetProtectedPaths 登记禁止通过本地富媒体路径读取的敏感文件或目录（如 config.yml、idmap.db、WebUI 数据目录）
func (c *Caller) SetProtectedPaths(paths ...string) {
	var cleaned []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		cleaned = append(cleaned, filepath.Clean(p))
		if real, err := filepath.EvalSymlinks(p); err == nil {
			cleaned = append(cleaned, filepath.Clean(real))
		}
	}
	c.mu.Lock()
	c.protectedPaths = cleaned
	c.mu.Unlock()
}

func (c *Caller) parseCQInText() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cqInText
}

// CacheMsg 缓存一条已构造的消息事件快照，供 get_msg 取回（有界，FIFO 淘汰）
func (c *Caller) CacheMsg(id int64, snap map[string]any) {
	if id == 0 || snap == nil {
		return
	}
	b, err := json.Marshal(stripInlineBase64(snap))
	if err != nil {
		return
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if _, exists := c.msgCache[id]; !exists {
		c.cacheOrder = append(c.cacheOrder, id)
		for len(c.cacheOrder) > msgCacheLimit {
			oldest := c.cacheOrder[0]
			c.cacheOrder = c.cacheOrder[1:]
			delete(c.msgCache, oldest)
		}
	}
	c.msgCache[id] = b
}

// cacheOutbound 把刚发出去的消息写入 get_msg 缓存，字段对齐 OneBot v11 / go-cqhttp：
// time / message_type / message_id / real_id / sender / message / raw_message，群另带 group / group_id。
func (c *Caller) cacheOutbound(mid int64, qqMsgID string, msg gjson.Result, messageType string, peerID int64, peerOpenID, groupOpenID string, notes []string) {
	if mid == 0 {
		return
	}
	message, raw := outboundMessageField(msg)
	self := c.getSelfID()
	snap := map[string]any{
		"time":         time.Now().Unix(),
		"message_type": messageType,
		"message_id":   mid,
		"real_id":      mid,
		"sender": map[string]any{
			"user_id":  self,
			"nickname": c.getNickname(),
		},
		"message":     message,
		"raw_message": raw,
		"user_id":     self,
		"qq_msg_id":   qqMsgID,
	}
	if messageType == "group" {
		snap["group"] = true
		snap["group_id"] = peerID
		if groupOpenID != "" {
			snap["group_openid"] = groupOpenID
		}
	} else {
		snap["group"] = false
		if peerID != 0 {
			snap["target_id"] = peerID // 私聊对方，go-cqhttp / LLOneBot 常见扩展
		}
		if peerOpenID != "" {
			snap["user_openid"] = peerOpenID
		}
	}
	c.CacheMsg(mid, snap)
	c.reportSent(snap, notes)
}

// outboundMessageField 把发送入参还原为 get_msg 的 message / raw_message。
func outboundMessageField(msg gjson.Result) (any, string) {
	if msg.IsArray() {
		var segs []any
		if err := json.Unmarshal([]byte(msg.Raw), &segs); err != nil || segs == nil {
			segs = []any{}
		}
		var raw strings.Builder
		for _, seg := range msg.Array() {
			typ := seg.Get("type").String()
			if typ == "text" {
				raw.WriteString(seg.Get("data.text").String())
				continue
			}
			raw.WriteString("[CQ:")
			raw.WriteString(typ)
			raw.WriteByte(']')
		}
		return segs, raw.String()
	}
	s := msg.String()
	return s, s
}

// CacheForward 缓存合并转发节点，供 get_forward_msg 取回（有界，FIFO 淘汰）
func (c *Caller) CacheForward(id string, nodes []map[string]any) {
	if id == "" || len(nodes) == 0 {
		return
	}
	b, err := json.Marshal(stripInlineBase64(nodes))
	if err != nil {
		return
	}
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if _, exists := c.fwdCache[id]; !exists {
		c.fwdOrder = append(c.fwdOrder, id)
		for len(c.fwdOrder) > fwdCacheLimit {
			oldest := c.fwdOrder[0]
			c.fwdOrder = c.fwdOrder[1:]
			delete(c.fwdCache, oldest)
		}
	}
	c.fwdCache[id] = b
}

// getForward 按 forward id 取回缓存的节点数组（JSON）
func (c *Caller) getForward(id string) (json.RawMessage, bool) {
	c.cacheMu.RLock()
	defer c.cacheMu.RUnlock()
	nodes, ok := c.fwdCache[id]
	return nodes, ok
}

// getCachedMsg 按 message_id 取回缓存的事件快照（JSON）
func (c *Caller) getCachedMsg(id int64) (json.RawMessage, bool) {
	c.cacheMu.RLock()
	defer c.cacheMu.RUnlock()
	snap, ok := c.msgCache[id]
	return snap, ok
}

// SetSelfID 更新 self_id
func (c *Caller) SetSelfID(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.selfID = id
}

// SetSender 注入 QQ 发送实现（由 qq.Client 在建立 openapi 后调用）
func (c *Caller) SetSender(s MessageSender) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sender = s
}

// SetReadyFunc 注入「QQ 连接是否已就绪」的查询，get_status 据此如实报告在线状态
func (c *Caller) SetReadyFunc(f func() bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ready = f
}

// online QQ 连接是否已就绪；没注入查询时按发送通道是否存在判断
func (c *Caller) online() bool {
	c.mu.RLock()
	f, s := c.ready, c.sender
	c.mu.RUnlock()
	if f != nil {
		return f()
	}
	return s != nil
}

// SetGatewayQuerier 注入 /gateway/bot 查询实现（由 qq.Client 在建立 openapi 后调用）
func (c *Caller) SetGatewayQuerier(q GatewayQuerier) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gateway = q
}

// getGatewayQuerier 读取已注入的网关查询器（可能为 nil）
func (c *Caller) getGatewayQuerier() GatewayQuerier {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.gateway
}

// getSelfID 读取当前 self_id
func (c *Caller) getSelfID() int64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.selfID
}

// SetNickname 由 READY 事件回调写入真实机器人用户名
func (c *Caller) SetNickname(name string) {
	c.mu.Lock()
	c.nickname = name
	c.mu.Unlock()
}

// getNickname 返回真实昵称，READY 前回退到 appID
func (c *Caller) getNickname() string {
	c.mu.RLock()
	n := c.nickname
	c.mu.RUnlock()
	if n == "" {
		return c.appID
	}
	return n
}

// getSender 读取已注入的发送通道（可能为 nil）
func (c *Caller) getSender() MessageSender {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sender
}

// Call 处理 OneBot v11 动作请求（按无额外权限的连接处理）
func (c *Caller) Call(action string, params gjson.Result) map[string]any {
	return c.callScoped(action, params, requestScope{})
}

// callScoped 处理动作请求；scope 为发起请求的连接权限
func (c *Caller) callScoped(action string, params gjson.Result, scope requestScope) map[string]any {
	start := time.Now()
	ret := c.dispatch(action, params, scope)
	c.logStandaloneAction(action, params, ret, start)
	return ret
}

// dispatch 按动作名分派到具体处理函数；scope 为发起请求的连接权限
func (c *Caller) dispatch(action string, params gjson.Result, scope requestScope) map[string]any {
	switch action {
	case "get_login_info":
		return ok(map[string]any{
			"user_id":  c.getSelfID(),
			"nickname": c.getNickname(),
		})
	case "get_status":
		// 如实报告：QQ 断线重连期间 online=false，框架可据此暂停发消息或提示
		on := c.online()
		return ok(map[string]any{"online": on, "good": on})
	case "get_version_info":
		return ok(map[string]any{
			"app_name":    c.appName,
			"app_version": c.appVersion,
			"protocol_version": map[string]any{
				"major": 1, "minor": 0, "patch": 0,
			},
		})
	case "send_group_msg":
		return c.sendGroup(params, false)
	case "send_private_msg":
		return c.sendPrivate(params, false)
	case "send_msg":
		return c.sendMsg(params, false)
	case "send_group_active_msg":
		return c.sendGroup(params, true)
	case "send_private_active_msg":
		return c.sendPrivate(params, true)
	case "put_interaction", "send_interaction_ack":
		return c.ackInteraction(params)
	case "delete_msg":
		return c.deleteMsg(params)
	case "get_msg":
		return c.getMsg(params)
	case "get_forward_msg":
		return c.getForwardMsg(params)
	case "get_openid":
		return c.getOpenid(params)
	case "get_gateway", "get_gateway_bot", "_get_gateway", "get_session_limit":
		return c.getGateway()
	case "get_group_info":
		return c.getGroupInfo(params)
	case "get_user_info", "get_stranger_info":
		return c.getUserInfo(params)
	case "get_message_quota":
		return c.getMessageQuota(params)
	case "get_group_bot_state":
		return c.getGroupBotState(params)
	case "get_group_member_info":
		return c.getGroupMemberInfo(params)
	case "get_group_member_list":
		return c.getGroupMemberList(params)
	case "get_group_join_requests", "get_group_system_msg":
		return c.getGroupJoinRequests(params)
	case "set_group_add_request":
		return c.setGroupAddRequest(params)
	case "set_group_ban":
		return c.setGroupBan(params)
	case "set_group_kick", "set_group_kick_members":
		return c.setGroupKick(params)
	case "get_group_blacklist":
		return c.getGroupBlacklist(params)
	case "set_group_blacklist":
		return c.setGroupBlacklist(params)
	case "set_input_status":
		return c.setInputStatus(params)
	case "get_group_ban", "get_group_mute":
		return c.getGroupBan(params)
	case "set_group_whole_ban":
		return failed(1404, "QQ群v2设置禁言接口仅支持成员级，不支持全员禁言")
	case "get_c2c_msg_state", "get_friend_msg_state":
		return c.getC2CMsgState(params)
	case "get_menu":
		return c.getMenu()
	case "set_menu":
		return c.setMenu(params)
	case "get_command_panels":
		return c.getCommandPanels(params)
	case "get_command_panel":
		return c.getCommandPanel(params)
	case "create_command_panel":
		return c.createCommandPanel(params)
	case "set_command_panel":
		return c.setCommandPanel(params)
	case "delete_command_panel":
		return c.deleteCommandPanel(params)
	case "set_command_panel_target":
		return c.setCommandPanelTarget(params)
	case "upload_media_image":
		return c.uploadMediaImage(params)
	case "get_media_image":
		return c.getMediaImage(params)
	case "get_media_images":
		return c.getMediaImages(params)
	case "delete_media_image":
		return c.deleteMediaImage(params)
	case "get_plugin_list":
		return c.getPluginList()
	case "call_plugin":
		return c.callPlugin(params, scope)
	default:
		// 插件注册的动作：内置动作优先，插件能力不会覆盖上面的任何一个
		if m := c.pluginManager(); m != nil && m.HasAction(action) {
			return c.callPluginAction(action, params, scope)
		}
		return failed(1404, "unsupported action: "+action)
	}
}

// getOpenid 把哈希后的 user_id/group_id 反查回 QQ 原始 openid
func (c *Caller) getOpenid(params gjson.Result) map[string]any {
	data := map[string]any{}
	if uid := params.Get("user_id").Int(); uid != 0 {
		if oid, ok := c.ids.OpenID(uid); ok {
			data["user_openid"] = oid
		}
	}
	if gid := params.Get("group_id").Int(); gid != 0 {
		if oid, ok := c.ids.OpenID(gid); ok {
			data["group_openid"] = oid
		}
	}
	if len(data) == 0 {
		return failed(1404, "未知 id 或未收到过相关消息")
	}
	return ok(data)
}

// getMsg 按 message_id 取回收到时缓存的消息（仅内存）
func (c *Caller) getMsg(params gjson.Result) map[string]any {
	id := params.Get("message_id").Int()
	if id == 0 {
		id = params.Get("message").Int() // 兼容误用 message= 传参
	}
	if id == 0 {
		return failed(1400, "缺少 message_id")
	}
	raw, found := c.getCachedMsg(id)
	if !found {
		return failed(1404, "消息不存在或未缓存")
	}
	var snap map[string]any
	if err := decodeJSONNumber(raw, &snap); err != nil {
		return failed(1500, "缓存的消息解析失败")
	}
	return ok(snap)
}

// decodeJSONNumber 解析 JSON，数字保留为 json.Number（19 位的编号不会丢精度）
func decodeJSONNumber(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(v)
}

// getForwardMsg 按 forward id 取回合并转发节点（go-cqhttp/NoneBot 兼容 messages 字段）
func (c *Caller) getForwardMsg(params gjson.Result) map[string]any {
	id := strings.TrimSpace(params.Get("id").String())
	if id == "" {
		id = strings.TrimSpace(params.Get("message_id").String())
	}
	if id == "" {
		return failed(1400, "缺少 id")
	}
	nodes, found := c.getForward(id)
	if !found || len(nodes) == 0 {
		return failed(1404, "未知 forward id")
	}
	var list []any
	if err := decodeJSONNumber(nodes, &list); err != nil {
		return failed(1500, "缓存的合并转发解析失败")
	}
	return ok(map[string]any{"messages": list})
}

// resolveGroupOpenID 从 group_id 反查群 openid
func (c *Caller) resolveGroupOpenID(params gjson.Result) (string, map[string]any) {
	// 也接受 group_openid：JS 等语言的数字精度只有 53 位，大的 group_id 传过来会变
	if oid := params.Get("group_openid").String(); oid != "" {
		return oid, nil
	}
	gid := params.Get("group_id").Int()
	if gid == 0 {
		return "", failed(1400, "缺少 group_id 或 group_openid")
	}
	oid, ok := c.ids.OpenID(gid)
	if !ok || oid == "" {
		return "", failed(1404, "未知 group_id 或未收到过该群消息")
	}
	return oid, nil
}

// getGroupInfo 获取群基本信息（官方白名单接口）
func (c *Caller) getGroupInfo(params gjson.Result) map[string]any {
	groupOpenID, fail := c.resolveGroupOpenID(params)
	if fail != nil {
		return fail
	}
	sender := c.getSender()
	if sender == nil {
		return failed(1404, "发送通道未就绪（QQ 连接尚未初始化）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	info, err := sender.GetGroupInfo(ctx, groupOpenID)
	if err != nil {
		return failed(1500, err.Error())
	}
	gid := params.Get("group_id").Int()
	if gid == 0 {
		gid = c.ids.ID(groupOpenID)
	}
	return ok(map[string]any{
		"group_id":          gid,
		"group_openid":      info.GroupOpenID,
		"group_name":        info.GroupName,
		"group_memo":        info.GroupFingerMemo,
		"group_finger_memo": info.GroupFingerMemo,
		"group_class_text":  info.GroupClassText,
		"group_tags":        info.GroupTags,
		"member_count":      info.GroupMemberNum,
		"max_member_count":  0,
	})
}

// 主动消息每天的上限（官方规则：每个群 / 每个用户每天 1000 条）
const activeDailyLimit = 1000

// getMessageQuota 查询某个群或用户当前的发消息额度：
// 被动回复（最近一条消息的凭证还剩多久、已回复几次、上限几次）和今天已发的主动消息条数。
// 群传 group_openid 或 group_id；单聊传 user_openid 或 user_id。数据来自 goqbot 自己的记录，重启后主动计数从 0 开始。
func (c *Caller) getMessageQuota(params gjson.Result) map[string]any {
	var scene idmap.Scene
	var openid string
	var st idmap.PassiveState
	if params.Get("group_openid").String() != "" || params.Get("group_id").Exists() {
		oid, fail := c.resolveGroupOpenID(params)
		if fail != nil {
			return fail
		}
		scene, openid, st = idmap.SceneGroup, oid, c.ids.GroupPassiveState(oid)
	} else {
		oid := params.Get("user_openid").String()
		if oid == "" {
			uid := params.Get("user_id").Int()
			if uid == 0 {
				return failed(1400, "缺少 group_id / group_openid 或 user_id / user_openid")
			}
			found := false
			if oid, found = c.ids.OpenID(uid); !found || oid == "" {
				return failed(1404, "未知 user_id 或未收到过该用户消息")
			}
		}
		scene, openid, st = idmap.SceneC2C, oid, c.ids.C2CPassiveState(oid)
	}
	unix := func(t time.Time) int64 {
		if t.IsZero() {
			return 0
		}
		return t.Unix()
	}
	sent := c.ids.ActiveToday(scene, openid)
	return ok(map[string]any{
		"scene": string(scene),
		"passive": map[string]any{
			"available":     st.Available,
			"kind":          st.Kind,
			"received_at":   unix(st.ReceivedAt),
			"expires_at":    unix(st.ExpiresAt),
			"ttl":           int(st.TTL.Seconds()),
			"replies_used":  st.RepliesUsed,
			"replies_limit": st.RepliesMax,
			"boosted":       st.Boosted,
		},
		"active": map[string]any{
			"sent_today":  sent,
			"daily_limit": activeDailyLimit,
			"remaining":   max(activeDailyLimit-sent, 0),
		},
	})
}

// getUserInfo 获取用户信息：调用 /v2/users/{user_openid}/info，返回官方响应的全部字段，
// 并补上 user_id、user_openid，以及 OneBot get_stranger_info 约定的 nickname / sex / age。
// 入参优先 user_openid，其次 user_id（需收到过这个用户的消息）。
func (c *Caller) getUserInfo(params gjson.Result) map[string]any {
	openid := params.Get("user_openid").String()
	uid := params.Get("user_id").Int()
	if openid == "" {
		if uid == 0 {
			return failed(1400, "缺少 user_id 或 user_openid")
		}
		oid, found := c.ids.OpenID(uid)
		if !found || oid == "" {
			return failed(1404, "未知 user_id 或未收到过该用户消息")
		}
		openid = oid
	}
	if uid == 0 {
		uid = c.ids.ID(openid)
	}
	sender := c.getSender()
	if sender == nil {
		return failed(1404, "发送通道未就绪（QQ 连接尚未初始化）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	info, err := sender.GetUserInfo(ctx, openid)
	if err != nil {
		return failed(1500, err.Error())
	}
	data := make(map[string]any, len(info)+5)
	for k, v := range info {
		data[k] = v
	}
	data["user_id"] = uid
	data["user_openid"] = openid
	if _, has := data["nickname"]; !has {
		if name, ok := info["username"].(string); ok {
			data["nickname"] = name
		} else {
			data["nickname"] = ""
		}
	}
	if _, has := data["sex"]; !has {
		data["sex"] = "unknown"
	}
	if _, has := data["age"]; !has {
		data["age"] = 0
	}
	return ok(data)
}

// getC2CMsgState 查询用户 C2C 主动消息推送开关（基于本地事件缓存，非官方接口）
// 入参优先 user_openid，其次 user_id；从未收到过该用户开关事件时 known=false。
func (c *Caller) getC2CMsgState(params gjson.Result) map[string]any {
	openid := params.Get("user_openid").String()
	uid := params.Get("user_id").Int()
	if openid == "" {
		if uid == 0 {
			return failed(1400, "缺少 user_id 或 user_openid")
		}
		oid, found := c.ids.OpenID(uid)
		if !found || oid == "" {
			return failed(1404, "未知 user_id 或未收到过该用户消息")
		}
		openid = oid
	}
	if uid == 0 {
		uid = c.ids.ID(openid)
	}
	st, known := c.ids.GetC2CMsgState(openid)
	data := map[string]any{
		"user_id":     uid,
		"user_openid": openid,
		"known":       known,
	}
	if known {
		data["allow_proactive_msg"] = st.Allow
		data["updated_at"] = st.UpdatedAt
	} else {
		data["allow_proactive_msg"] = nil
		data["updated_at"] = 0
	}
	return ok(data)
}

// getGroupBotState 获取机器人群内状态（官方白名单接口）
func (c *Caller) getGroupBotState(params gjson.Result) map[string]any {
	groupOpenID, fail := c.resolveGroupOpenID(params)
	if fail != nil {
		return fail
	}
	sender := c.getSender()
	if sender == nil {
		return failed(1404, "发送通道未就绪（QQ 连接尚未初始化）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, err := sender.GetGroupBotState(ctx, groupOpenID)
	if err != nil {
		return failed(1500, err.Error())
	}
	return ok(map[string]any{
		"group_id":            params.Get("group_id").Int(),
		"group_openid":        groupOpenID,
		"member_openid":       st.MemberOpenID,
		"joined_at":           st.JoinedAt,
		"allow_proactive_msg": st.AllowProactiveMsg,
		"recv_msg_setting":    st.RecvMsgSetting,
		"member_role":         st.MemberRole,
	})
}

// getGroupMemberInfo 获取群成员信息。
// user_id=self_id 时走 bot_state（额外带主动推送/收消息设置）；查他人走官方 members/{member_openid}。
func (c *Caller) getGroupMemberInfo(params gjson.Result) map[string]any {
	groupOpenID, fail := c.resolveGroupOpenID(params)
	if fail != nil {
		return fail
	}
	uid := params.Get("user_id").Int()
	if uid == 0 {
		return failed(1400, "缺少 user_id")
	}
	sender := c.getSender()
	if sender == nil {
		return failed(1404, "发送通道未就绪（QQ 连接尚未初始化）")
	}
	gid := params.Get("group_id").Int()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if uid == c.getSelfID() {
		st, err := sender.GetGroupBotState(ctx, groupOpenID)
		if err != nil {
			return failed(1500, err.Error())
		}
		role := st.MemberRole
		if role == "" {
			role = "member"
		}
		return ok(map[string]any{
			"group_id":            gid,
			"user_id":             uid,
			"nickname":            c.getNickname(),
			"card":                "",
			"sex":                 "unknown",
			"age":                 0,
			"area":                "",
			"join_time":           0,
			"last_sent_time":      0,
			"level":               "0",
			"role":                role,
			"unfriendly":          false,
			"title":               "",
			"title_expire_time":   0,
			"card_changeable":     false,
			"joined_at":           st.JoinedAt,
			"allow_proactive_msg": st.AllowProactiveMsg,
			"recv_msg_setting":    st.RecvMsgSetting,
			"member_openid":       st.MemberOpenID,
			"bot":                 true,
		})
	}

	memberOpenID, okOID := c.ids.OpenID(uid)
	if !okOID || memberOpenID == "" {
		return failed(1404, "未知 user_id 或未收到过该用户消息")
	}
	m, err := sender.GetGroupMember(ctx, groupOpenID, memberOpenID)
	if err != nil {
		return failed(1500, err.Error())
	}
	return ok(c.oneBotGroupMember(gid, *m))
}

// getGroupMemberList 获取群成员列表（官方白名单；每次最多 30 条，cursor 分页）
func (c *Caller) getGroupMemberList(params gjson.Result) map[string]any {
	groupOpenID, fail := c.resolveGroupOpenID(params)
	if fail != nil {
		return fail
	}
	sender := c.getSender()
	if sender == nil {
		return failed(1404, "发送通道未就绪（QQ 连接尚未初始化）")
	}
	cursor := params.Get("cursor").String()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	list, err := sender.GetGroupMembers(ctx, groupOpenID, cursor)
	if err != nil {
		return failed(1500, err.Error())
	}
	gid := params.Get("group_id").Int()
	members := make([]map[string]any, 0, len(list.Members))
	for _, m := range list.Members {
		members = append(members, c.oneBotGroupMember(gid, m))
	}
	return ok(map[string]any{
		"group_id":     gid,
		"group_openid": groupOpenID,
		"members":      members,
		"next_cursor":  list.NextCursor,
	})
}

// oneBotGroupMember 把官方群成员转成 OneBot 成员字段 + 官方扩展
func (c *Caller) oneBotGroupMember(gid int64, m GroupMember) map[string]any {
	role := m.MemberRole
	if role == "" {
		role = "member"
	}
	return map[string]any{
		"group_id":          gid,
		"user_id":           c.ids.ID(m.MemberOpenID),
		"nickname":          m.Username,
		"card":              "",
		"sex":               "unknown",
		"age":               0,
		"area":              "",
		"join_time":         0,
		"last_sent_time":    0,
		"level":             "0",
		"role":              role,
		"unfriendly":        false,
		"title":             "",
		"title_expire_time": 0,
		"card_changeable":   false,
		"joined_at":         m.JoinedAt,
		"member_openid":     m.MemberOpenID,
		"user_openid":       m.MemberOpenID,
		"username":          m.Username,
		"member_role":       role,
		"bot":               m.Bot,
		"union_openid":      m.UnionOpenID,
	}
}

// joinRequestListMaxLimit 官方入群申请列表单页最大条数
const joinRequestListMaxLimit = 50

// getGroupJoinRequests 拉取入群申请列表（需群管理员）
func (c *Caller) getGroupJoinRequests(params gjson.Result) map[string]any {
	groupOpenID, fail := c.resolveGroupOpenID(params)
	if fail != nil {
		return fail
	}
	sender := c.getSender()
	if sender == nil {
		return failed(1404, "发送通道未就绪（QQ 连接尚未初始化）")
	}
	cursor := params.Get("cursor").String()
	limit := int(params.Get("limit").Int())
	if limit > joinRequestListMaxLimit {
		limit = joinRequestListMaxLimit // 官方单页最多 50 条；不传或 ≤0 时用官方默认 20
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	list, err := sender.GetGroupJoinRequests(ctx, groupOpenID, cursor, limit)
	if err != nil {
		return failed(1500, err.Error())
	}
	items := make([]map[string]any, 0, len(list.List))
	for _, jr := range list.List {
		c.ids.PutJoinRequest(jr.JoinRequestID, idmap.JoinRequestMeta{
			GroupOpenID:   groupOpenID,
			MemberOpenID:  jr.MemberOpenID,
			JoinRequestID: jr.JoinRequestID,
		})
		items = append(items, map[string]any{
			"join_request_id": jr.JoinRequestID,
			"flag":            jr.JoinRequestID,
			"user_id":         c.ids.ID(jr.MemberOpenID),
			"user_openid":     jr.MemberOpenID,
			"union_openid":    jr.UnionOpenID,
			"username":        jr.Username,
			"apply_at":        jr.ApplyAt,
			"apply_source":    jr.ApplySource,
			"invited_by":      jr.InvitedBy,
			"bot":             jr.Bot,
			"comment":         jr.VerifyMessage,
			"verify_method":   jr.VerifyMethod,
			"risk_tips":       jr.RiskTips,
		})
	}
	return ok(map[string]any{
		"group_id":     params.Get("group_id").Int(),
		"group_openid": groupOpenID,
		"list":         items,
		"next_cursor":  list.NextCursor,
	})
}

// setGroupAddRequest 处理加群请求（需群管理员）
func (c *Caller) setGroupAddRequest(params gjson.Result) map[string]any {
	flag := strings.TrimSpace(params.Get("flag").String())
	if flag == "" {
		flag = strings.TrimSpace(params.Get("join_request_id").String())
	}
	if flag == "" {
		return failed(1400, "缺少 flag / join_request_id")
	}
	meta, okMeta := c.ids.GetJoinRequest(flag)
	if !okMeta {
		// 允许调用方显式传入 group_id + user_id 兜底
		groupOpenID := ""
		memberOpenID := ""
		if gid := params.Get("group_id").Int(); gid != 0 {
			if oid, ok := c.ids.OpenID(gid); ok {
				groupOpenID = oid
			}
		}
		if uid := params.Get("user_id").Int(); uid != 0 {
			if oid, ok := c.ids.OpenID(uid); ok {
				memberOpenID = oid
			}
		}
		if groupOpenID == "" || memberOpenID == "" {
			return failed(1404, "未知 flag：未收到对应入群申请事件，且未提供可反查的 group_id/user_id")
		}
		meta = idmap.JoinRequestMeta{
			GroupOpenID:   groupOpenID,
			MemberOpenID:  memberOpenID,
			JoinRequestID: flag,
		}
	}
	approve := true
	if params.Get("approve").Exists() {
		approve = params.Get("approve").Bool()
	}
	op := "approve"
	if !approve {
		op = "decline"
	}
	reason := params.Get("reason").String()
	if reason == "" {
		reason = params.Get("reject_reason").String()
	}
	blacklist := params.Get("add_to_member_blacklist").Bool()
	if params.Get("blacklist").Exists() {
		blacklist = params.Get("blacklist").Bool()
	}
	sender := c.getSender()
	if sender == nil {
		return failed(1404, "发送通道未就绪（QQ 连接尚未初始化）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sender.ApproveGroupJoinRequest(ctx, meta.GroupOpenID, meta.MemberOpenID, meta.JoinRequestID, op, reason, blacklist); err != nil {
		return failed(1500, err.Error())
	}
	c.ids.DeleteJoinRequest(flag)
	return ok(map[string]any{})
}

// setGroupBan 设置/解除群成员禁言（需群管理员）
func (c *Caller) setGroupBan(params gjson.Result) map[string]any {
	groupOpenID, fail := c.resolveGroupOpenID(params)
	if fail != nil {
		return fail
	}
	// 单人：顶层 user_id / user_openid + duration [+ op]；批量：members=[{user_id|user_openid, duration, op}, ...]
	items := []gjson.Result{params}
	if m := params.Get("members"); m.IsArray() {
		items = m.Array()
	}
	if len(items) == 0 {
		return failed(1400, "members 为空")
	}
	if len(items) > groupMuteBatchLimit {
		return failed(1400, fmt.Sprintf("单次最多设置 %d 人", groupMuteBatchLimit))
	}
	ops := make([]MuteOp, 0, len(items))
	for i, it := range items {
		op, fail := c.parseMuteItem(it)
		if fail != nil {
			if len(items) > 1 {
				fail["message"] = fmt.Sprintf("members[%d]: %v", i, fail["message"])
				fail["wording"] = fail["message"]
			}
			return fail
		}
		ops = append(ops, op)
	}
	sender := c.getSender()
	if sender == nil {
		return failed(1404, "发送通道未就绪（QQ 连接尚未初始化）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sender.SetGroupMute(ctx, groupOpenID, ops); err != nil {
		return failed(1500, err.Error())
	}
	return ok(map[string]any{})
}

// groupMuteBatchLimit 官方设置群成员禁言接口单次最多操作的成员数
const groupMuteBatchLimit = 20

// groupMemberBatchLimit 官方群成员批量移除、群黑名单操作单次最多操作的成员数
const groupMemberBatchLimit = 20

// groupBlacklistMaxLimit 官方群黑名单查询单页最大条数
const groupBlacklistMaxLimit = 100

// inputStatusMaxSeconds 官方单聊「输入中」状态最长持续秒数；inputStatusDefaultSeconds 不传 duration 时的默认值
const (
	inputStatusMaxSeconds     = 60
	inputStatusDefaultSeconds = 10
)

// groupWhitelistFailure 白名单类群管理接口（批量移除、群黑名单）失败时的返回：
// 11253 表示机器人还没开通这个接口，需要向 QQ 开放平台申请
func groupWhitelistFailure(err error) map[string]any {
	if qqErrCode(err) == 11253 {
		return failed(1403, "该接口需要向 QQ 开放平台申请开通（白名单能力，QQ 错误码 11253）")
	}
	return failed(1500, err.Error())
}

// resolveUserOpenID 取单个用户 openid：优先 user_openid，其次 user_id
func (c *Caller) resolveUserOpenID(params gjson.Result) (string, map[string]any) {
	if oid := strings.TrimSpace(params.Get("user_openid").String()); oid != "" {
		return oid, nil
	}
	uid := params.Get("user_id").Int()
	if uid == 0 {
		return "", failed(1400, "缺少 user_id 或 user_openid")
	}
	oid, found := c.ids.OpenID(uid)
	if !found || oid == "" {
		return "", failed(1404, "未知 user_id 或未收到过该用户消息")
	}
	return oid, nil
}

// resolveMemberOpenIDs 取一组成员 openid，去重并保持顺序。可以混用：
// user_openids / member_openids（数组）、user_openid / member_openid（单个）、
// user_ids（数组）、user_id（单个或数组，兼容 NapCat 的 set_group_kick_members）。单次最多 groupMemberBatchLimit 人
func (c *Caller) resolveMemberOpenIDs(params gjson.Result) ([]string, map[string]any) {
	var out []string
	seen := map[string]bool{}
	add := func(oid string) {
		oid = strings.TrimSpace(oid)
		if oid != "" && !seen[oid] {
			seen[oid] = true
			out = append(out, oid)
		}
	}
	listOf := func(v gjson.Result) []gjson.Result {
		if v.IsArray() {
			return v.Array()
		}
		if v.Exists() {
			return []gjson.Result{v}
		}
		return nil
	}
	for _, k := range []string{"user_openids", "member_openids", "user_openid", "member_openid"} {
		for _, v := range listOf(params.Get(k)) {
			add(v.String())
		}
	}
	for _, k := range []string{"user_ids", "user_id"} {
		for _, v := range listOf(params.Get(k)) {
			uid := v.Int()
			if uid == 0 {
				continue
			}
			oid, found := c.ids.OpenID(uid)
			if !found || oid == "" {
				return nil, failed(1404, fmt.Sprintf("未知 user_id %d（未收到过该用户消息）", uid))
			}
			add(oid)
		}
	}
	if len(out) == 0 {
		return nil, failed(1400, "缺少 user_id 或 user_openid")
	}
	if len(out) > groupMemberBatchLimit {
		return nil, failed(1400, fmt.Sprintf("单次最多操作 %d 人", groupMemberBatchLimit))
	}
	return out, nil
}

// userIDsOf 把一组 openid 转成 OneBot user_id；空列表返回空数组（不是 null）
func (c *Caller) userIDsOf(openIDs []string) []int64 {
	ids := make([]int64, 0, len(openIDs))
	for _, oid := range openIDs {
		ids = append(ids, c.ids.ID(oid))
	}
	return ids
}

// orEmpty nil 切片转成空切片，返回给插件时是 [] 而不是 null
func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// setGroupKick 移出群成员（官方批量移除接口，白名单能力）：
// set_group_kick（OneBot 标准，单人）和 set_group_kick_members（NapCat，多人）都走这里；
// reject_add_request 或 add_to_member_blacklist 为 true 时同时加入群黑名单
func (c *Caller) setGroupKick(params gjson.Result) map[string]any {
	groupOpenID, fail := c.resolveGroupOpenID(params)
	if fail != nil {
		return fail
	}
	members, fail := c.resolveMemberOpenIDs(params)
	if fail != nil {
		return fail
	}
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	blacklist := params.Get("reject_add_request").Bool() || params.Get("add_to_member_blacklist").Bool()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := sender.BatchRemoveGroupMembers(ctx, groupOpenID, members, blacklist)
	if err != nil {
		return groupWhitelistFailure(err)
	}
	return ok(map[string]any{
		"result":                  resp.RemoveMembersResult,
		"blacklist_fail_user_ids": c.userIDsOf(resp.AddToMemberBlacklistFailOpenIDs),
		"blacklist_fail_openids":  orEmpty(resp.AddToMemberBlacklistFailOpenIDs),
	})
}

// getGroupBlacklist 查询群黑名单（白名单能力）：cursor 分页，limit 默认 20、最大 100
func (c *Caller) getGroupBlacklist(params gjson.Result) map[string]any {
	groupOpenID, fail := c.resolveGroupOpenID(params)
	if fail != nil {
		return fail
	}
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	limit := int(params.Get("limit").Int())
	if limit > groupBlacklistMaxLimit {
		limit = groupBlacklistMaxLimit
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	list, err := sender.GetGroupBlacklist(ctx, groupOpenID, params.Get("cursor").String(), limit)
	if err != nil {
		return groupWhitelistFailure(err)
	}
	users := make([]map[string]any, 0, len(list.Users))
	for _, u := range list.Users {
		if u == nil || u.MemberOpenID == "" {
			continue
		}
		item := map[string]any{
			"user_id":     c.ids.ID(u.MemberOpenID),
			"user_openid": u.MemberOpenID,
			"nickname":    u.Username,
			"banned_at":   u.BannedAt,
			"bot":         u.Bot,
		}
		if t, err := time.Parse(time.RFC3339, u.BannedAt); err == nil {
			item["banned_time"] = t.Unix()
		}
		if u.UnionOpenID != "" {
			item["union_openid"] = u.UnionOpenID
		}
		users = append(users, item)
	}
	return ok(map[string]any{
		"group_id":     c.ids.ID(groupOpenID),
		"group_openid": groupOpenID,
		"users":        users,
		"next_cursor":  list.NextCursor,
	})
}

// setGroupBlacklist 群黑名单操作（白名单能力）：op=add 拉黑（官方只允许拉黑不在群里的人）/ del 移出黑名单
func (c *Caller) setGroupBlacklist(params gjson.Result) map[string]any {
	groupOpenID, fail := c.resolveGroupOpenID(params)
	if fail != nil {
		return fail
	}
	op := strings.ToLower(strings.TrimSpace(params.Get("op").String()))
	if op != "add" && op != "del" {
		return failed(1400, "op 只能是 add（拉黑）或 del（移出黑名单）")
	}
	members, fail := c.resolveMemberOpenIDs(params)
	if fail != nil {
		return fail
	}
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := sender.SetGroupBlacklist(ctx, groupOpenID, op, members)
	if err != nil {
		return groupWhitelistFailure(err)
	}
	return ok(map[string]any{
		"fail_user_ids": c.userIDsOf(resp.FailOpenIDs),
		"fail_openids":  orEmpty(resp.FailOpenIDs),
	})
}

// setInputStatus 单聊显示「对方正在输入...」（官方 msg_type=6）。
// duration（或 input_second）为持续秒数，默认 10、最长 60；有被动凭证（最近收到的单聊消息或事件）时作为被动消息发送，
// active=true 时不带凭证。实测不占用被动回复次数。兼容 NapCat 的 set_input_status（event_type 参数忽略）
func (c *Caller) setInputStatus(params gjson.Result) map[string]any {
	userOpenID, fail := c.resolveUserOpenID(params)
	if fail != nil {
		return fail
	}
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	seconds := params.Get("duration").Int()
	if !params.Get("duration").Exists() {
		seconds = params.Get("input_second").Int()
	}
	if seconds <= 0 {
		seconds = inputStatusDefaultSeconds
	}
	if seconds > inputStatusMaxSeconds {
		seconds = inputStatusMaxSeconds
	}
	var msgID, eventID string
	if !params.Get("active").Bool() {
		if id, kind, found := c.ids.LazyC2C(userOpenID); found {
			if kind == "event" {
				eventID = id
			} else {
				msgID = id
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sender.SendC2CInputNotify(ctx, userOpenID, msgID, eventID, int(seconds)); err != nil {
		return failed(1500, err.Error())
	}
	return ok(map[string]any{
		"duration": seconds,
		"passive":  msgID != "" || eventID != "",
	})
}

// parseMuteItem 解析一条禁言操作：成员取 user_openid（优先）或 user_id；
// op 可选 add / update / del，缺省时 duration>0 为 add、否则为 del；add/update 需 duration>0（秒）
func (c *Caller) parseMuteItem(it gjson.Result) (MuteOp, map[string]any) {
	memberOpenID := strings.TrimSpace(it.Get("user_openid").String())
	if memberOpenID == "" {
		memberOpenID = strings.TrimSpace(it.Get("member_openid").String())
	}
	if memberOpenID == "" {
		uid := it.Get("user_id").Int()
		if uid == 0 {
			return MuteOp{}, failed(1400, "缺少 user_id 或 user_openid")
		}
		oid, found := c.ids.OpenID(uid)
		if !found || oid == "" {
			return MuteOp{}, failed(1404, "未知 user_id 或未收到过该用户消息")
		}
		memberOpenID = oid
	}
	duration := it.Get("duration").Int() // 秒；0=解除
	op := strings.ToLower(strings.TrimSpace(it.Get("op").String()))
	switch op {
	case "":
		op = "add"
		if duration <= 0 {
			op = "del"
		}
	case "add", "update":
		if duration <= 0 {
			return MuteOp{}, failed(1400, "op="+op+" 时 duration 必须大于 0（秒）")
		}
	case "del":
	default:
		return MuteOp{}, failed(1400, "op 只能是 add / update / del")
	}
	return onebotMuteOp(op, memberOpenID, duration), nil
}

// onebotMuteOp 构造禁言操作
func onebotMuteOp(op, memberOpenID string, durationSec int64) MuteOp {
	m := MuteOp{Op: op, MemberOpenID: memberOpenID}
	if op == "add" || op == "update" {
		m.MuteExpireAt = time.Now().Add(time.Duration(durationSec) * time.Second).Format(time.RFC3339)
	}
	return m
}

// getGroupBan 查询群禁言状态（需群管理员）
func (c *Caller) getGroupBan(params gjson.Result) map[string]any {
	groupOpenID, fail := c.resolveGroupOpenID(params)
	if fail != nil {
		return fail
	}
	sender := c.getSender()
	if sender == nil {
		return failed(1404, "发送通道未就绪（QQ 连接尚未初始化）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, err := sender.GetGroupMute(ctx, groupOpenID)
	if err != nil {
		return failed(1500, err.Error())
	}
	members := make([]map[string]any, 0, len(st.Members))
	for _, m := range st.Members {
		members = append(members, map[string]any{
			"user_id":        c.ids.ID(m.MemberOpenID),
			"user_openid":    m.MemberOpenID,
			"mute_expire_at": m.MuteExpireAt,
			"username":       m.Username,
			"union_openid":   m.UnionOpenID,
		})
	}
	return ok(map[string]any{
		"group_id":     params.Get("group_id").Int(),
		"group_openid": groupOpenID,
		"global_mode":  st.GlobalMode,
		"members":      members,
	})
}

// ---- 自定义菜单与指令面板 ----

// okJSON 把任意可 JSON 序列化的值转为 OneBot 成功响应 data（map）
func okJSON(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return failed(1500, "序列化响应失败: "+err.Error())
	}
	var data map[string]any
	if err := json.Unmarshal(b, &data); err != nil {
		return failed(1500, "解析响应失败: "+err.Error())
	}
	if data == nil {
		data = map[string]any{}
	}
	return ok(data)
}

// requireSender 取发送通道；未就绪时返回失败响应
func (c *Caller) requireSender() (MessageSender, map[string]any) {
	sender := c.getSender()
	if sender == nil {
		return nil, failed(1404, "发送通道未就绪（QQ 连接尚未初始化）")
	}
	return sender, nil
}

// getMenu 查询全局自定义菜单
func (c *Caller) getMenu() map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := sender.GetMenu(ctx)
	if err != nil {
		return failed(1500, err.Error())
	}
	return okJSON(resp)
}

// setMenu 修改全局自定义菜单（整体覆盖）
func (c *Caller) setMenu(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	var req dto.MenuPutReq
	if err := json.Unmarshal([]byte(params.Raw), &req); err != nil {
		return failed(1400, "参数解析失败: "+err.Error())
	}
	// 兼容 params.menu 或直接传 items
	if len(req.Menu.Items) == 0 {
		if items := params.Get("items"); items.Exists() {
			_ = json.Unmarshal([]byte(items.Raw), &req.Menu.Items)
		}
	}
	if len(req.Menu.Items) == 0 {
		return failed(1400, "缺少 menu.items")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := sender.SetMenu(ctx, &req)
	if err != nil {
		return failed(1500, err.Error())
	}
	return okJSON(resp)
}

// getCommandPanels 查询指令面板列表
func (c *Caller) getCommandPanels(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	scope := strings.TrimSpace(params.Get("scope").String())
	if scope == "" {
		return failed(1400, "缺少 scope（c2c/group/channel/dm）")
	}
	pager := &dto.PanelListPager{
		Scope:  scope,
		Limit:  int(params.Get("limit").Int()),
		Cursor: params.Get("cursor").String(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := sender.ListCommandPanels(ctx, pager)
	if err != nil {
		return failed(1500, err.Error())
	}
	return okJSON(resp)
}

// getCommandPanel 查询指令面板详情
func (c *Caller) getCommandPanel(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	panelID := strings.TrimSpace(params.Get("panel_id").String())
	if panelID == "" {
		return failed(1400, "缺少 panel_id")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := sender.GetCommandPanel(ctx, panelID)
	if err != nil {
		return failed(1500, err.Error())
	}
	return okJSON(resp)
}

// createCommandPanel 创建指令面板
func (c *Caller) createCommandPanel(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	var req dto.PanelCreateReq
	if err := json.Unmarshal([]byte(params.Raw), &req); err != nil {
		return failed(1400, "参数解析失败: "+err.Error())
	}
	if strings.TrimSpace(req.Scope) == "" {
		return failed(1400, "缺少 scope（c2c/group/channel/dm）")
	}
	if len(req.Panel.Items) == 0 {
		return failed(1400, "缺少 panel.items")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := sender.CreateCommandPanel(ctx, &req)
	if err != nil {
		return failed(1500, err.Error())
	}
	return okJSON(resp)
}

// setCommandPanel 修改指令面板（整体覆盖）
func (c *Caller) setCommandPanel(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	panelID := strings.TrimSpace(params.Get("panel_id").String())
	if panelID == "" {
		return failed(1400, "缺少 panel_id")
	}
	var req dto.PanelPutReq
	if err := json.Unmarshal([]byte(params.Raw), &req); err != nil {
		return failed(1400, "参数解析失败: "+err.Error())
	}
	if len(req.Panel.Items) == 0 {
		return failed(1400, "缺少 panel.items")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := sender.SetCommandPanel(ctx, panelID, &req)
	if err != nil {
		return failed(1500, err.Error())
	}
	return okJSON(resp)
}

// deleteCommandPanel 删除指令面板
func (c *Caller) deleteCommandPanel(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	panelID := strings.TrimSpace(params.Get("panel_id").String())
	if panelID == "" {
		return failed(1400, "缺少 panel_id")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sender.DeleteCommandPanel(ctx, panelID); err != nil {
		return failed(1500, err.Error())
	}
	return ok(map[string]any{})
}

// uploadMediaImage 上传素材图片，返回 qqbot-media:// 引用链接（供 markdown 引用）。
// 同内容且未过期的素材默认直接复用（data.cached=true），force=true 强制重新上传。
func (c *Caller) uploadMediaImage(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	m := c.parseMediaData(params.Get("file").String(), params.Get("url").String(), params.Get("name").String())
	if m == nil {
		return failed(1400, "缺少或无法读取 file（支持 base64://、file://、本地绝对路径、http(s)）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	info, err := sender.UploadMediaImage(ctx, *m, params.Get("force").Bool())
	if err != nil {
		return failed(1500, err.Error())
	}
	return okJSON(info)
}

// getMediaImage 按 image_id / sha1 / file_name 查询素材是否已上传且仍有效
func (c *Caller) getMediaImage(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	q := MediaImageQuery{
		ImageID: strings.TrimSpace(params.Get("image_id").String()),
		SHA1:    strings.TrimSpace(params.Get("sha1").String()),
	}
	// file_name 允许直接传本地路径，按 basename 匹配
	if name := strings.TrimSpace(params.Get("file_name").String()); name != "" {
		q.FileName = filepath.Base(strings.TrimPrefix(name, "file://"))
	}
	if q.ImageID == "" && q.SHA1 == "" && q.FileName == "" {
		return failed(1400, "缺少查询条件（image_id / sha1 / file_name 至少一个）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	images, err := sender.FindMediaImages(ctx, q)
	if err != nil {
		return failed(1500, err.Error())
	}
	if images == nil {
		images = []*MediaImageInfo{}
	}
	return ok(map[string]any{"found": len(images) > 0, "images": images})
}

// getMediaImages 查询素材图片列表
func (c *Caller) getMediaImages(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	pager := &dto.MediaImageListPager{Cursor: params.Get("cursor").String()}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := sender.ListMediaImages(ctx, pager)
	if err != nil {
		return failed(1500, err.Error())
	}
	return okJSON(resp)
}

// deleteMediaImage 删除素材图片
func (c *Caller) deleteMediaImage(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	imageID := strings.TrimSpace(params.Get("image_id").String())
	if imageID == "" {
		return failed(1400, "缺少 image_id")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sender.DeleteMediaImage(ctx, imageID); err != nil {
		return failed(1500, err.Error())
	}
	return ok(map[string]any{})
}

// setCommandPanelTarget 修改指令面板关联对象
func (c *Caller) setCommandPanelTarget(params gjson.Result) map[string]any {
	sender, fail := c.requireSender()
	if fail != nil {
		return fail
	}
	panelID := strings.TrimSpace(params.Get("panel_id").String())
	if panelID == "" {
		return failed(1400, "缺少 panel_id")
	}
	var req dto.PanelTargetReq
	if err := json.Unmarshal([]byte(params.Raw), &req); err != nil {
		return failed(1400, "参数解析失败: "+err.Error())
	}
	if strings.TrimSpace(req.Op) == "" {
		return failed(1400, "缺少 op（add/del）")
	}
	if len(req.UserOpenids) == 0 && len(req.GroupOpenids) == 0 {
		return failed(1400, "缺少 user_openids 或 group_openids")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sender.SetCommandPanelTarget(ctx, panelID, &req); err != nil {
		return failed(1500, err.Error())
	}
	return ok(map[string]any{})
}

// getGateway 查询 /gateway/bot，返回 ws 接入点与连接频控（剩余可建连次数等）
func (c *Caller) getGateway() map[string]any {
	q := c.getGatewayQuerier()
	if q == nil {
		return failed(1404, "gateway 查询器未就绪（QQ 连接尚未初始化）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := q(ctx)
	if err != nil {
		return failed(1500, err.Error())
	}
	data := map[string]any{
		"url":             info.URL,
		"shards":          info.Shards,
		"total":           info.Total,
		"remaining":       info.Remaining,
		"reset_after":     info.ResetAfter,
		"max_concurrency": info.MaxConcurrency,
	}
	if info.Fallback {
		// /gateway/bot 不可用时改用 /gateway，它只返回 url，查不到剩余连接次数
		data["fallback"] = true
		data["note"] = "/gateway/bot 不可用，已改用 /gateway：只有 url，分片数和频控是默认值"
	}
	return ok(data)
}

// logSend 渲染一条"发消息"边框块（成功绿/失败红）。reply 等 note 嵌套在段/模式与结果之间。
func (c *Caller) logSend(action, sceneLabel string, sceneID int64, out *OutMessage, params gjson.Result, qqMsgID string, mid int64, start time.Time, err error) {
	tone := prettylog.ToneSend
	if err != nil {
		tone = prettylog.ToneErr
	}
	title := "发消息 · " + action
	if sceneLabel != "" {
		title += " · " + sceneLabel + " " + strconv.FormatInt(sceneID, 10)
	}
	blk := prettylog.New(title, tone)
	if c.debug {
		blk.Row("接口", action)
		if p := c.safeParamSummary(action, params); p != "" {
			blk.Row("参数", p)
		}
		if err != nil {
			blk.Row("状态", prettylog.Fail("failed"))
		} else {
			blk.Row("状态", prettylog.Ok("ok")+"  retcode=0")
		}
	}
	if out != nil {
		blk.Row("段", partSummary(out))
		blk.Row("模式", sendMode(out))
		for _, n := range out.Notes {
			inner := prettylog.New(n.Title, toneForNote(n.Fail))
			inner.Row("内容", n.Content)
			if c.debug {
				inner.Row("id", strconv.FormatInt(n.ID, 10))
				inner.Row("缓存", boolCN(n.Cached))
				inner.Row("被动", boolCN(n.Passive))
				inner.Row("引用", boolCN(n.HasRef))
			}
			blk.Nest(inner)
		}
	}
	elapsed := time.Since(start).Round(time.Millisecond).String()
	if err != nil {
		blk.Row("结果", prettylog.Fail("✘ 失败 "+err.Error()))
		if c.debug {
			blk.Row("耗时", elapsed)
		}
	} else {
		res := prettylog.Ok("✔ 成功")
		if mid != 0 {
			res += fmt.Sprintf("  message_id=%d", mid)
		}
		if qqMsgID != "" {
			res += prettylog.Dim("  QQ " + midEllipsis(qqMsgID, 14, 8))
		}
		if !c.debug {
			res += prettylog.Dim("  耗时 " + elapsed)
		}
		blk.Row("结果", res)
		if c.debug {
			blk.Row("耗时", elapsed)
		}
	}
	blk.Emit()
	if err != nil {
		c.reportSendFailed(sceneLabel, sceneID, action, out, params, err)
	}
}

// toneForNote 发消息日志中嵌套说明的配色：失败用错误色，否则用发送色
func toneForNote(fail bool) prettylog.Tone {
	if fail {
		return prettylog.ToneErr
	}
	return prettylog.ToneSend
}

// boolCN 布尔值转「是 / 否」，用于日志展示
func boolCN(v bool) string {
	if v {
		return "是"
	}
	return "否"
}

// isSendAction 是否为发消息动作（这类动作由 logSend 输出专门的日志块）
func isSendAction(action string) bool {
	switch action {
	case "send_group_msg", "send_private_msg", "send_msg",
		"send_group_active_msg", "send_private_active_msg":
		return true
	}
	return false
}

// isBoxedAction 是否为自行输出日志块的动作（撤回、互动回执等）
func isBoxedAction(action string) bool {
	switch action {
	case "delete_msg", "put_interaction", "send_interaction_ack":
		return true
	}
	return false
}

// isHandshakeAction 是否为下游连接时的例行查询动作（非 debug 模式下不打印日志）
func isHandshakeAction(action string) bool {
	switch action {
	case "get_login_info", "get_status", "get_version_info":
		return true
	}
	return false
}

// logStandaloneAction 为发消息以外的动作输出日志块；debug 模式下额外展示接口、参数、状态与耗时
func (c *Caller) logStandaloneAction(action string, params gjson.Result, ret map[string]any, start time.Time) {
	if isSendAction(action) || isBoxedAction(action) {
		return
	}
	if isHandshakeAction(action) && !c.debug {
		return
	}
	okRet := ret["status"] == "ok"
	tone := prettylog.ToneSend
	if !okRet {
		tone = prettylog.ToneErr
	}
	blk := prettylog.New("动作 · "+action, tone)
	blk.Row("内容", c.actionContent(action, params, ret))
	if c.debug {
		blk.Row("接口", action)
		if p := c.safeParamSummary(action, params); p != "" {
			blk.Row("参数", p)
		}
		if okRet {
			blk.Row("状态", prettylog.Ok("ok")+"  retcode=0")
		} else {
			blk.Row("状态", prettylog.Fail(fmt.Sprintf("failed  retcode=%v", ret["retcode"])))
		}
		blk.Row("耗时", time.Since(start).Round(time.Millisecond).String())
	}
	blk.Emit()
}

// paramSummary 日志用参数摘要：只展示常见 id 类字段，避免把消息正文等长内容打进日志
func paramSummary(params gjson.Result) string {
	if !params.Exists() || params.Raw == "" || params.Raw == "{}" || params.Raw == "null" {
		return ""
	}
	keys := []string{
		"group_id", "user_id", "message_id", "message_type", "id", "flag",
		"panel_id", "interaction_id", "duration", "approve", "code",
		"openid", "cursor", "limit",
	}
	var parts []string
	for _, k := range keys {
		v := params.Get(k)
		if !v.Exists() || v.Raw == "" || v.Raw == "null" || v.Raw == "0" {
			continue
		}
		parts = append(parts, k+"="+v.String())
	}
	if len(parts) == 0 {
		raw := params.Raw
		if len(raw) > 200 {
			raw = raw[:200] + "…"
		}
		return raw
	}
	return strings.Join(parts, " ")
}

// safeParamSummary 日志用参数摘要；插件动作的参数可能含凭证，只展示插件名与能力名
func (c *Caller) safeParamSummary(action string, params gjson.Result) string {
	if c.isPluginAction(action) {
		return pluginParamSummary(params)
	}
	return paramSummary(params)
}

// actionContent 动作日志「内容」行：失败时为错误信息，成功时为该动作的结果摘要
func (c *Caller) actionContent(action string, params gjson.Result, ret map[string]any) string {
	if c.isPluginAction(action) {
		return pluginActionContent(action, params, ret)
	}
	if ret["status"] != "ok" {
		if m, ok := ret["message"].(string); ok && m != "" {
			return m
		}
		return fmt.Sprintf("失败 retcode=%v", ret["retcode"])
	}
	data, _ := ret["data"].(map[string]any)
	if data == nil {
		return "成功"
	}
	prefer := []string{"message_id", "user_id", "group_id", "nickname", "user_openid", "group_openid",
		"member_role", "allow_proactive_msg", "remaining", "url", "stream_id", "next_cursor"}
	var parts []string
	for _, k := range prefer {
		if v, ok := data[k]; ok && v != nil && fmt.Sprint(v) != "" {
			parts = append(parts, fmt.Sprintf("%s=%v", k, v))
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf("成功 字段×%d", len(data))
	}
	return strings.Join(parts, " ")
}

// partSummary 汇总待发送消息段，如 'text("ok"), image, markdown'
func partSummary(out *OutMessage) string {
	if out == nil || len(out.Parts) == 0 {
		return "(空)"
	}
	parts := make([]string, 0, len(out.Parts))
	for _, p := range out.Parts {
		switch p.Kind {
		case PartText:
			parts = append(parts, fmt.Sprintf("text(%q)", clip(p.Text, 30)))
		case PartImage:
			parts = append(parts, "image")
		case PartVideo:
			parts = append(parts, "video")
		case PartRecord:
			parts = append(parts, "record")
		case PartFile:
			parts = append(parts, "file")
		case PartMarkdown:
			parts = append(parts, "markdown")
		case PartCard:
			parts = append(parts, fmt.Sprintf("card(%q)", clip(p.Card.Content.Title, 30)))
		}
	}
	if out.Keyboard != nil {
		parts = append(parts, "keyboard")
	}
	return strings.Join(parts, ", ")
}

// sendMode 描述发送模式：被动(msg_id/event)/互动召回/主动，并标注是否带 message_reference 引用。
func sendMode(out *OutMessage) string {
	var base string
	switch {
	case out.Stream != nil:
		base = fmt.Sprintf("流式(state=%d,index=%d", out.Stream.State, out.Stream.Index)
		if out.Stream.InputMode != "" || out.Stream.Reset {
			mode := out.Stream.InputMode
			if mode == "" {
				mode = "replace"
			}
			base += ",mode=" + mode
		}
		if out.Stream.ContentType != "" {
			base += "," + out.Stream.ContentType
		}
		base += ")"
		if out.Stream.ID != "" {
			base += " id=" + midEllipsis(out.Stream.ID, 14, 8)
		}
		return base
	case out.IsWakeup:
		base = "互动召回(is_wakeup)"
	case out.EventID != "":
		base = "被动(event) " + midEllipsis(out.EventID, 14, 8)
	case out.MsgID != "":
		base = "被动 msg_id=" + midEllipsis(out.MsgID, 14, 8)
	default:
		base = "主动"
	}
	if out.RefMsgID != "" {
		base += " +引用=" + midEllipsis(out.RefMsgID, 14, 8)
	}
	return base
}

// ok 构造 OneBot 成功响应（status=ok, retcode=0）
func ok(data map[string]any) map[string]any {
	return map[string]any{"status": "ok", "retcode": 0, "data": data}
}

// failed 构造 OneBot 失败响应（status=failed，附错误码与文案）
func failed(retcode int, msg string) map[string]any {
	return map[string]any{"status": "failed", "retcode": retcode, "data": nil, "message": msg, "wording": msg}
}

// sendMsg 按 message_type 分派
func (c *Caller) sendMsg(params gjson.Result, active bool) map[string]any {
	mt := params.Get("message_type").Str
	if mt == "" {
		if params.Get("group_id").Exists() && params.Get("group_id").Raw != "0" && params.Get("group_id").Str != "0" {
			mt = "group"
		} else {
			mt = "private"
		}
	}
	if mt == "group" {
		return c.sendGroup(params, active)
	}
	return c.sendPrivate(params, active)
}

// sendGroup 发群消息：解析 message、按需套用被动 msg_id/event_id（active 时强制主动），
// 调用 QQ 发送并分配 message_id，打印发消息日志块
func (c *Caller) sendGroup(params gjson.Result, active bool) map[string]any {
	action := "send_group_msg"
	if active {
		action = "send_group_active_msg"
	}
	start := time.Now()
	sender := c.getSender()
	if sender == nil {
		c.logSend(action, "群", params.Get("group_id").Int(), nil, params, "", 0, start, fmt.Errorf("QQ 发送通道未就绪"))
		return failed(1404, "QQ 发送通道未就绪")
	}
	groupID := params.Get("group_id").Int()
	groupOpenID, okID := c.ids.OpenID(groupID)
	if !okID {
		c.logSend(action, "群", groupID, nil, params, "", 0, start, fmt.Errorf("未知 group_id（尚未收到该群消息）"))
		return failed(1400, "未知 group_id（尚未收到该群消息）")
	}
	out := c.parseMessage(params.Get("message"), false)
	passiveOnly := !active && params.Get("passive_only").Bool()
	if active {
		out.MsgID = "" // 强制主动：忽略 reply、不套 lazy
		out.EventID = ""
		out.RefMsgID = ""
	} else {
		if r := out.reply; r != nil && (out.MsgID != "" || out.RefMsgID != "") && (r.scene != string(idmap.SceneGroup) || r.groupOpenID != groupOpenID) {
			// 别的群或私聊里的消息既不能当这个群的被动凭证，也不能跨会话引用
			out.MsgID = ""
			out.RefMsgID = ""
			out.Notes = append(out.Notes, SendNote{Title: "reply", Content: "引用的不是这个群的消息，不作被动回复，也不显示引用", Fail: true})
		}
		if out.MsgID == "" {
			userOpenID := ""
			if uid := params.Get("user_id").Int(); uid != 0 {
				userOpenID, _ = c.ids.OpenID(uid)
			}
			if id, kind, found := c.ids.LazyGroup(groupOpenID, userOpenID); found {
				if kind == "event" {
					out.EventID = id
				} else {
					out.MsgID = id
				}
			}
		}
	}
	if passiveOnly && out.MsgID == "" && out.EventID == "" {
		c.logSend(action, "群", groupID, out, params, "", 0, start, fmt.Errorf("passive_only：无可用被动凭证，未降级主动"))
		return failed(RetNoPassive, "无可用被动凭证（passive_only=true，未降级为主动消息）")
	}
	if !out.HasContent() {
		c.logSend(action, "群", groupID, out, params, "", 0, start, fmt.Errorf("空消息"))
		return failed(1400, "空消息")
	}
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout(out))
	defer cancel()
	qqMsgID, refIdx, err := sender.SendGroup(ctx, groupOpenID, out)
	if err != nil {
		c.logSend(action, "群", groupID, out, params, "", 0, start, err)
		return failed(1500, err.Error())
	}
	stats.RecordSent()
	if out.MsgID == "" && out.EventID == "" {
		c.ids.AddActive(idmap.SceneGroup, groupOpenID)
	}
	mid := c.ids.AllocMsgID(idmap.MsgMeta{
		MsgID: qqMsgID, RefIdx: refIdx, GroupOpenID: groupOpenID, Scene: idmap.SceneGroup, Time: time.Now(), Outbound: true,
	})
	c.cacheOutbound(mid, qqMsgID, params.Get("message"), "group", groupID, "", groupOpenID, failedNotes(out))
	c.logSend(action, "群", groupID, out, params, qqMsgID, mid, start, nil)
	return ok(map[string]any{"message_id": mid})
}

// sendTimeout 按消息里的富媒体体积估算发送整体超时。
// 纯文本/小图仍是 30s 快速失败；带本地大文件（分片上传）时按体积放宽，
// 保守速率 512KB/s 折算上传耗时，封顶 30 分钟，避免大视频被 30s 硬截断。
func sendTimeout(out *OutMessage) time.Duration {
	const base = 30 * time.Second
	var mediaBytes int64
	for i := range out.Parts {
		p := &out.Parts[i]
		switch p.Kind {
		case PartImage:
			mediaBytes += int64(len(p.Image.Base64)) * 3 / 4
		case PartVideo, PartRecord, PartFile:
			mediaBytes += int64(len(p.Media.Base64)) * 3 / 4
		}
	}
	if mediaBytes <= 0 {
		return base
	}
	d := base + time.Duration(mediaBytes/(512*1024))*time.Second
	if max := 30 * time.Minute; d > max {
		d = max
	}
	return d
}

// sendPrivate 发私聊(C2C)消息：逻辑同 sendGroup，按 user_id 定位 openid 与被动凭证
func (c *Caller) sendPrivate(params gjson.Result, active bool) map[string]any {
	action := "send_private_msg"
	wakeup := params.Get("is_wakeup").Bool()
	if wakeup {
		action = "send_private_wakeup_msg"
	} else if active {
		action = "send_private_active_msg"
	}
	start := time.Now()
	sender := c.getSender()
	if sender == nil {
		c.logSend(action, "私聊", params.Get("user_id").Int(), nil, params, "", 0, start, fmt.Errorf("QQ 发送通道未就绪"))
		return failed(1404, "QQ 发送通道未就绪")
	}
	userID := params.Get("user_id").Int()
	userOpenID, okID := c.ids.OpenID(userID)
	if !okID {
		c.logSend(action, "私聊", userID, nil, params, "", 0, start, fmt.Errorf("未知 user_id（尚未收到该用户消息）"))
		return failed(1400, "未知 user_id（尚未收到该用户消息）")
	}
	out := c.parseMessage(params.Get("message"), true)
	passiveOnly := !active && params.Get("passive_only").Bool()
	if wakeup && passiveOnly {
		c.logSend(action, "私聊", userID, out, params, "", 0, start, fmt.Errorf("is_wakeup 与 passive_only 互斥"))
		return failed(1400, "is_wakeup 与 passive_only 互斥")
	}
	// 群消息私聊回复：msg_id 可以用群消息的，但只能私聊回复这条群消息的发送者（要求是好友）。
	// 有效时间与次数按群消息规则（60 分钟、5 次；开发者是群主或管理员时 50 次），和群内回复共用次数
	if r := out.reply; r != nil && r.userOpenID != userOpenID {
		if out.MsgID != "" || out.RefMsgID != "" {
			out.Notes = append(out.Notes, SendNote{Title: "reply", Content: "引用的消息不是这个用户发的，私聊不能用它作被动回复", Fail: true})
		}
		out.MsgID = ""
		out.RefMsgID = ""
	} else if r != nil && r.scene == string(idmap.SceneGroup) {
		out.RefMsgID = "" // 私聊里不能引用群消息，只用它的 msg_id
		out.MsgID = ""
		if !r.outbound && r.msgID != "" && !r.at.IsZero() && time.Since(r.at) < idmap.GroupPassiveTTL {
			out.MsgID = r.msgID
			out.Notes = append(out.Notes, SendNote{Title: "reply", Content: "群消息私聊回复：用该群消息的 msg_id 私聊回复发送者"})
		} else {
			out.Notes = append(out.Notes, SendNote{Title: "reply", Content: "群消息私聊回复：这条群消息已超过 60 分钟，不能再用", Fail: true})
		}
	}
	// is_wakeup：单聊互动召回消息，与 msg_id/event_id 互斥，故强制走主动语义（不套被动凭证）
	if wakeup {
		out.IsWakeup = true
		out.MsgID = ""
		out.EventID = ""
		out.RefMsgID = ""
	} else if active {
		out.MsgID = "" // 强制主动：忽略 reply、不套 lazy
		out.EventID = ""
		out.RefMsgID = ""
	} else if out.MsgID == "" {
		if id, kind, found := c.ids.LazyC2C(userOpenID); found {
			if kind == "event" {
				out.EventID = id
			} else {
				out.MsgID = id
			}
		}
	}
	if passiveOnly && out.MsgID == "" && out.EventID == "" {
		c.logSend(action, "私聊", userID, out, params, "", 0, start, fmt.Errorf("passive_only：无可用被动凭证，未降级主动"))
		return failed(RetNoPassive, "无可用被动凭证（passive_only=true，未降级为主动消息）")
	}
	if !out.HasContent() {
		c.logSend(action, "私聊", userID, out, params, "", 0, start, fmt.Errorf("空消息"))
		return failed(1400, "空消息")
	}
	if out.Stream != nil && out.Stream.Index > 0 && out.Stream.ID == "" {
		c.logSend(action, "私聊", userID, out, params, "", 0, start, fmt.Errorf("流式续帧缺少 stream id"))
		return failed(1400, "流式续帧(index>=1)必须在 stream 段带上首帧返回的 stream_id")
	}
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout(out))
	defer cancel()
	qqMsgID, refIdx, err := sender.SendC2C(ctx, userOpenID, out)
	if err != nil {
		c.logSend(action, "私聊", userID, out, params, "", 0, start, err)
		return failed(1500, err.Error())
	}
	stats.RecordSent()
	if out.MsgID == "" && out.EventID == "" && !out.IsWakeup {
		c.ids.AddActive(idmap.SceneC2C, userOpenID)
	}
	mid := c.ids.AllocMsgID(idmap.MsgMeta{
		MsgID: qqMsgID, RefIdx: refIdx, UserOpenID: userOpenID, Scene: idmap.SceneC2C, Time: time.Now(), Outbound: true,
	})
	c.cacheOutbound(mid, qqMsgID, params.Get("message"), "private", userID, userOpenID, "", failedNotes(out))
	c.logSend(action, "私聊", userID, out, params, qqMsgID, mid, start, nil)
	data := map[string]any{"message_id": mid}
	if out.Stream != nil {
		// 流式：把平台返回的 id 作为 stream_id 回传，供插件在后续分片的 stream.id 里回填；
		// remain_msg_len 为该流剩余可写字符数（平台未返回时为 -1）
		data["stream_id"] = qqMsgID
		data["remain_msg_len"] = out.StreamRemainLen
	}
	return ok(data)
}

// ackInteraction 回执互动事件（按钮点击），由 NoneBot 决定 code（默认 0=成功）
func (c *Caller) ackInteraction(params gjson.Result) map[string]any {
	start := time.Now()
	sender := c.getSender()
	if sender == nil {
		c.logBoxed("互动回执 · put_interaction", "put_interaction", params, start, fmt.Errorf("QQ 发送通道未就绪"),
			[2]string{"内容", "QQ 发送通道未就绪"})
		return failed(1404, "QQ 发送通道未就绪")
	}
	id := params.Get("interaction_id").String()
	if id == "" {
		c.logBoxed("互动回执 · put_interaction", "put_interaction", params, start, fmt.Errorf("缺少 interaction_id"),
			[2]string{"内容", "缺少 interaction_id"})
		return failed(1400, "缺少 interaction_id")
	}
	code := int(params.Get("code").Int())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := sender.AckInteraction(ctx, id, code)
	rows := [][2]string{
		{"内容", fmt.Sprintf("interaction=%s code=%d", midEllipsis(id, 14, 8), code)},
	}
	c.logBoxed("互动回执 · put_interaction", "put_interaction", params, start, err, rows...)
	if err != nil {
		return failed(1500, err.Error())
	}
	return ok(map[string]any{})
}

// logBoxed 已有专用标题的动作框（撤回/回执）。默认名称+内容+结果；debug 再加接口/参数/状态/耗时。
func (c *Caller) logBoxed(title, action string, params gjson.Result, start time.Time, err error, rows ...[2]string) {
	tone := prettylog.ToneSend
	if err != nil {
		tone = prettylog.ToneErr
	}
	blk := prettylog.New(title, tone)
	for _, r := range rows {
		blk.Row(r[0], r[1])
	}
	elapsed := time.Since(start).Round(time.Millisecond).String()
	if err != nil {
		blk.Row("结果", prettylog.Fail("✘ 失败 "+err.Error()))
	} else {
		blk.Row("结果", prettylog.Ok("✔ 成功"))
	}
	if c.debug {
		blk.Row("接口", action)
		if p := paramSummary(params); p != "" {
			blk.Row("参数", p)
		}
		if err != nil {
			blk.Row("状态", prettylog.Fail("failed"))
		} else {
			blk.Row("状态", prettylog.Ok("ok")+"  retcode=0")
		}
	}
	blk.Row("耗时", elapsed)
	blk.Emit()
}

// deleteMsg 撤回消息：按 message_id 查回 QQ msg_id 与场景，调用对应撤回接口
func (c *Caller) deleteMsg(params gjson.Result) map[string]any {
	start := time.Now()
	sender := c.getSender()
	if sender == nil {
		c.logBoxed("撤回 · delete_msg", "delete_msg", params, start, fmt.Errorf("QQ 发送通道未就绪"),
			[2]string{"内容", "QQ 发送通道未就绪"})
		return failed(1404, "QQ 发送通道未就绪")
	}
	mid := params.Get("message_id").Int()
	meta, found := c.ids.Msg(mid)
	if !found || meta.MsgID == "" {
		c.logBoxed("撤回 · delete_msg", "delete_msg", params, start, fmt.Errorf("未知 message_id"),
			[2]string{"内容", fmt.Sprintf("未知 message_id=%d", mid)})
		return failed(1400, "未知 message_id")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	if meta.Scene == idmap.SceneGroup {
		err = sender.RetractGroup(ctx, meta.GroupOpenID, meta.MsgID)
	} else {
		err = sender.RetractC2C(ctx, meta.UserOpenID, meta.MsgID)
	}
	row := [2]string{"内容", fmt.Sprintf("message_id=%d QQ=%s", mid, midEllipsis(meta.MsgID, 14, 8))}
	if err != nil {
		code := qqErrCode(err)
		if code == 40064010 {
			// 机器人自己之前已经撤回过：结果就是消息已撤回，按成功返回
			c.logBoxed("撤回 · delete_msg", "delete_msg", params, start, nil, row, [2]string{"说明", "这条消息之前已经撤回过（QQ 40064010），按成功处理"})
			return ok(map[string]any{"already_recalled": true})
		}
		retcode, reason := recallFailure(code)
		if reason == "" {
			c.logBoxed("撤回 · delete_msg", "delete_msg", params, start, err, row)
			return failed(retcode, err.Error())
		}
		c.logBoxed("撤回 · delete_msg", "delete_msg", params, start, err, row, [2]string{"原因", reason})
		return failed(retcode, fmt.Sprintf("撤回失败：%s（QQ 错误码 %d）", reason, code))
	}
	c.logBoxed("撤回 · delete_msg", "delete_msg", params, start, nil, row)
	return ok(map[string]any{})
}

// recallFailure 撤回失败时，按 QQ 错误码给出 OneBot retcode 和中文原因；不认识的错误码 reason 为空。
// 错误码来自官方「撤回群聊消息」「撤回单聊消息」接口文档。
func recallFailure(code int) (retcode int, reason string) {
	switch code {
	case 40064009:
		return 1500, "这条消息已经被其他成员撤回了"
	case 40064004:
		return 1500, "消息发出已超过 2 分钟，不能再撤回"
	case 40062003:
		return 1403, "没有权限：机器人不是群管理员，或者要撤回的是群主 / 管理员的消息"
	case 40061002:
		return 1400, "message_id 无效"
	case 40061001:
		return 1400, "请求参数无效"
	case 306009:
		return 1400, "用户 openid 无效"
	case 50065001:
		return 1500, "QQ 服务端撤回失败，请稍后再试"
	}
	return 1500, ""
}

// qqErrCode 取出 QQ 开放平台返回内容里的业务错误码（err_code / code），取不到时返回 0
func qqErrCode(err error) int {
	var e *errs.Err
	if !errors.As(err, &e) {
		return 0
	}
	body := gjson.Parse(e.Text())
	for _, k := range []string{"err_code", "code"} {
		if v := body.Get(k).Int(); v != 0 {
			return int(v)
		}
	}
	return 0
}

// cqRE 匹配 CQ 码段 [CQ:type,k=v,...]，用于解析 CQ 字符串形式的消息。
// 宽松匹配：类型不分大小写，参数允许多余的逗号（如 [CQ:at,qq=123,]）和参数名两边的空格
var cqRE = regexp.MustCompile(`\[CQ:([a-zA-Z0-9_.-]+)\s*((?:,[^\[\]]*)?)\]`)

// mdAtRE 匹配 markdown 正文里的各种艾特写法：CQ 艾特码、<qqbot-at-user id="…" />、旧写法 <@…>、<qqbot-at-everyone />
var mdAtRE = regexp.MustCompile(`(?i:\[CQ:at\s*((?:,[^\[\]]*)?)\])|<qqbot-at-user\s+id="([^"]*)"\s*/>|<@!?([0-9A-Za-z_-]+)>|<qqbot-at-everyone\s*/>`)

// atTag 把 OneBot at 段的 qq 值转成 QQ 的艾特标签。
// private=true 是私聊：QQ 私聊不支持艾特，有 name 时改成文字「@name」，否则去掉。
// 返回要写进消息的文字（可能为空）和一条发送说明（没有问题时为 nil）
func (c *Caller) atTag(qq, name string, private bool) (string, *SendNote) {
	qq = strings.TrimSpace(qq)
	name = strings.TrimSpace(name)
	note := func(fail bool, format string, a ...any) *SendNote {
		return &SendNote{Title: "at", Content: fmt.Sprintf(format, a...), Fail: fail}
	}
	if qq == "" {
		return "", note(true, "at 段缺少 qq，已去掉")
	}
	if strings.EqualFold(qq, "all") {
		if private {
			return "", note(false, "私聊不支持艾特全体成员，已去掉")
		}
		// 官方：群文字消息和 markdown 消息都支持；机器人要是群管理员，每个群每天只能发 1 次
		return qqAtEveryone, nil
	}
	id, err := strconv.ParseInt(qq, 10, 64)
	if err != nil || id <= 0 {
		return "", note(true, "qq=%q 不是有效的数字 ID，已去掉", qq)
	}
	if id == c.getSelfID() {
		return "", note(false, "艾特的是机器人自己，已去掉")
	}
	if private {
		if name != "" {
			return "@" + name, note(false, "私聊不支持艾特，qq=%d 已改成文字「@%s」", id, name)
		}
		return "", note(false, "私聊不支持艾特，qq=%d 已去掉", id)
	}
	openid, found := c.ids.OpenID(id)
	if !found {
		return "", note(true, "qq=%d 找不到对应的 QQ 用户（这个人还没在机器人能看到的地方发过消息），已去掉", id)
	}
	return `<qqbot-at-user id="` + openid + `" />`, nil
}

// qqAtEveryone QQ 官方「@全体成员」的写法（群文字消息和 markdown 消息都能用）
const qqAtEveryone = "<qqbot-at-everyone />"

// convertMarkdownAt 处理 markdown 正文里的艾特：
// 群聊里把 CQ 艾特码和填了数字 ID 的写法换成 <qqbot-at-user id="openid" />，已经是 openid 的保持不变；
// [CQ:at,qq=all] 和旧写法 <@all> / <@everyone> 换成 <qqbot-at-everyone />；
// 私聊不支持艾特，所有艾特写法都去掉（CQ 码带 name 时改成文字「@name」）
func (c *Caller) convertMarkdownAt(content string, private bool) (string, []SendNote) {
	var notes []SendNote
	res := mdAtRE.ReplaceAllStringFunc(content, func(m string) string {
		sub := mdAtRE.FindStringSubmatch(m)
		switch {
		case strings.HasPrefix(m, "["):
			p := parseCQParams(sub[1])
			tag, n := c.atTag(p["qq"], p["name"], private)
			if n != nil {
				n.Content = "markdown 里：" + n.Content
				notes = append(notes, *n)
			}
			return tag
		case private:
			notes = append(notes, SendNote{Title: "at", Content: "私聊不支持艾特，已去掉 markdown 里的 " + m})
			return ""
		}
		if strings.EqualFold(sub[3], "all") || strings.EqualFold(sub[3], "everyone") {
			return qqAtEveryone // 旧写法的 @全体成员
		}
		id := sub[2] + sub[3]
		if id == "" || !isSmallDigits(id) {
			return m // openid 或 <qqbot-at-everyone />，原样保留
		}
		tag, n := c.atTag(id, "", false)
		if n != nil {
			n.Content = "markdown 里：" + n.Content
			notes = append(notes, *n)
		}
		return tag
	})
	return res, notes
}

// isSmallDigits 判断是不是能放进 int64 的纯数字（OneBot 数字 ID）；32 位的 openid 即使全是数字也放不下，不会被误判
func isSmallDigits(s string) bool {
	if len(s) == 0 || len(s) > 19 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

// cqUnescape 还原 CQ 码转义字符
func cqUnescape(s string) string {
	r := strings.NewReplacer("&#91;", "[", "&#93;", "]", "&#44;", ",", "&amp;", "&")
	return r.Replace(s)
}

// parseMessage 解析 OneBot message（array 或 CQ 字符串）为 OutMessage。
// 按 NoneBot 发来的段顺序构建 Parts：同类连续文本/at 合并为一个 PartText，
// 遇到 image/markdown 段时先 flush 文本缓冲，再追加对应 Part。
// private=true 表示发往私聊（私聊不支持艾特，at 会被去掉或改成文字）。
func (c *Caller) parseMessage(msg gjson.Result, private bool) *OutMessage {
	out := &OutMessage{}
	var text strings.Builder
	cqInText := c.parseCQInText()
	flushText := func() {
		if text.Len() > 0 {
			out.Parts = append(out.Parts, MessagePart{Kind: PartText, Text: text.String()})
			text.Reset()
		}
	}
	var addSeg func(typ string, data gjson.Result)
	// parseCQ 把一段 CQ 字符串拆成 CQ 段和普通文字，CQ 段按对应类型处理
	parseCQ := func(raw string) {
		idx := 0
		for _, loc := range cqRE.FindAllStringSubmatchIndex(raw, -1) {
			if loc[0] > idx {
				text.WriteString(cqUnescape(raw[idx:loc[0]]))
			}
			typ := strings.ToLower(raw[loc[2]:loc[3]])
			data := parseCQParams(raw[loc[4]:loc[5]])
			addSeg(typ, gjson.Parse(mustJSON(data)))
			idx = loc[1]
		}
		if idx < len(raw) {
			text.WriteString(cqUnescape(raw[idx:]))
		}
	}
	addSeg = func(typ string, data gjson.Result) {
		switch typ {
		case "text":
			t := data.Get("text").String()
			if cqInText && strings.Contains(t, "[CQ:") {
				parseCQ(t) // onebot.parse_cq_in_text=true：文字段里的 CQ 码也转换
			} else {
				text.WriteString(t)
			}
		case "at":
			tag, note := c.atTag(data.Get("qq").String(), data.Get("name").String(), private)
			text.WriteString(tag)
			if note != nil {
				out.Notes = append(out.Notes, *note)
			}
		case "image":
			img := c.parseImageData(data.Get("file").String(), data.Get("url").String())
			if img != nil {
				flushText()
				out.Parts = append(out.Parts, MessagePart{Kind: PartImage, Image: *img})
			}
		case "video":
			if m := c.parseMediaData(data.Get("file").String(), data.Get("url").String(), data.Get("name").String()); m != nil {
				flushText()
				out.Parts = append(out.Parts, MessagePart{Kind: PartVideo, Media: *m})
			}
		case "record", "voice", "audio":
			if m := c.parseMediaData(data.Get("file").String(), data.Get("url").String(), data.Get("name").String()); m != nil {
				flushText()
				out.Parts = append(out.Parts, MessagePart{Kind: PartRecord, Media: *m})
			}
		case "file":
			if m := c.parseMediaData(data.Get("file").String(), data.Get("url").String(), data.Get("name").String()); m != nil {
				flushText()
				out.Parts = append(out.Parts, MessagePart{Kind: PartFile, Media: *m})
			}
		case "markdown":
			if md, kb := parseMarkdownSeg(data); md != nil {
				if md.Content != "" {
					var notes []SendNote
					md.Content, notes = c.convertMarkdownAt(md.Content, private)
					out.Notes = append(out.Notes, notes...)
				}
				flushText()
				out.Parts = append(out.Parts, MessagePart{Kind: PartMarkdown, Markdown: md, Keyboard: kb})
			}
		case "keyboard", "button":
			// 独立消息按钮段：官方 keyboard 与 msg_type 平级，可挂在文本/富媒体/卡片/markdown 任一消息上，
			// 这里挂到本次最后一条发出的消息上
			kb, reason := parseKeyboardSeg(data)
			if kb == nil {
				filelog.Warnf("[onebot] %s 段无法解析为消息按钮，已忽略: %s", typ, reason)
				out.Notes = append(out.Notes, SendNote{Title: typ, Content: reason, Fail: true})
				return
			}
			out.Keyboard = kb
		case "share", "card":
			// 图文卡片 msg_type=8：兼容 OneBot v11 share 段 {url,title,content,image}
			// 与官方同名字段 {title,description,url,pic_url}
			card, reason := parseCardSeg(data)
			if card == nil {
				filelog.Warnf("[onebot] %s 段无法转为图文卡片，已忽略: %s", typ, reason)
				out.Notes = append(out.Notes, SendNote{Title: typ, Content: reason, Fail: true})
				return
			}
			flushText()
			out.Parts = append(out.Parts, MessagePart{Kind: PartCard, Card: card})
		case "stream":
			// 流式消息（仅 C2C，走独立接口 stream_messages）：
			//   state 1 生成中 / 10 结束（旧值 11/20 自动按 1/10 兼容）；
			//   id 首帧不填，后续帧回填上一帧返回的 stream_id；index 从 0 递增；
			//   input_mode append(默认，文本为增量) / replace(文本为当前全量，须以已发送前缀开头)，旧字段 reset=true 等同 replace；
			//   content_type text(默认) / markdown。分片正文走相邻 text 段（或 markdown 段）。
			state := int32(data.Get("state").Int())
			if v := data.Get("input_state"); v.Exists() {
				state = int32(v.Int())
			}
			id := data.Get("id").String()
			if id == "" {
				id = data.Get("stream_msg_id").String()
			}
			out.Stream = &dto.Stream{
				State:       state,
				ID:          id,
				Index:       int32(data.Get("index").Int()),
				Reset:       data.Get("reset").Bool(),
				InputMode:   data.Get("input_mode").String(),
				ContentType: data.Get("content_type").String(),
			}
		case "reply":
			// NoneBot MessageSegment.reply 的 id 多为字符串；兼容数字
			rid := data.Get("id").Int()
			if rid == 0 {
				if s := strings.TrimSpace(data.Get("id").String()); s != "" {
					rid, _ = strconv.ParseInt(s, 10, 64)
				}
			}
			if rid == 0 {
				out.Notes = append(out.Notes, SendNote{
					Title: "reply", Content: "缺少有效 id", Fail: true,
				})
				break
			}
			out.replyID = rid
			if meta, found := c.ids.Msg(rid); found && meta.MsgID != "" {
				// 引用条用 REFIDX；被动 msg_id 只能用「用户入站且未过期」的凭证。
				// 机器人自己发出的消息（Outbound）没有被动窗口，拿它当 msg_id 会 40034005「已过期」。
				out.RefMsgID = meta.RefIdx
				out.reply = &replyTarget{scene: string(meta.Scene), groupOpenID: meta.GroupOpenID, userOpenID: meta.UserOpenID, msgID: meta.MsgID, at: meta.Time, outbound: meta.Outbound}
				if c.ids.PassiveOK(meta) {
					out.MsgID = meta.MsgID
				}
				note := SendNote{Title: "reply", ID: rid, Cached: true, Passive: out.MsgID != "", HasRef: meta.RefIdx != ""}
				switch {
				case meta.RefIdx != "" && out.MsgID != "":
					note.Content = fmt.Sprintf("命中 message_id=%d → 被动 msg_id=%s，引用 REFIDX=%s", rid, meta.MsgID, meta.RefIdx)
				case meta.RefIdx != "":
					note.Content = fmt.Sprintf("命中 message_id=%d → 仅引用 REFIDX=%s（出站或被动窗口已过，msg_id 交由 lazy）", rid, meta.RefIdx)
				case out.MsgID != "":
					note.Content = fmt.Sprintf("命中 message_id=%d → 被动 msg_id=%s，但无 REFIDX（无法渲染引用气泡）", rid, meta.MsgID)
				default:
					note.Content = fmt.Sprintf("命中 message_id=%d → 无 REFIDX 且不能作被动凭证", rid)
				}
				out.Notes = append(out.Notes, note)
			} else {
				out.Notes = append(out.Notes, SendNote{
					Title: "reply", ID: rid, Content: fmt.Sprintf("message_id=%d 未命中本机缓存，无法引用（将退化为主动消息）", rid), Fail: true,
				})
			}
		}
	}

	if msg.IsArray() {
		for _, seg := range msg.Array() {
			addSeg(seg.Get("type").String(), seg.Get("data"))
		}
	} else {
		// CQ 字符串：交替提取 CQ 段与普通文本
		parseCQ(msg.String())
	}
	flushText()
	return out
}

// parseMarkdownSeg 解析 markdown 段的 data.data（见 src/markdown_segment.py 构建格式）。
// 支持模板 markdown(custom_template_id+params) 与原生 markdown(content)，
// keyboard 来源优先级：data.keyboard > 顶层 rows。
// 兼容 data.data 为 base64:// 字符串的形式。
func parseMarkdownSeg(data gjson.Result) (*dto.Markdown, *keyboard.MessageKeyboard) {
	inner := data.Get("data")
	var raw string
	if inner.Type == gjson.String {
		s := inner.String()
		if strings.HasPrefix(s, "base64://") {
			if b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "base64://")); err == nil {
				raw = string(b)
			} else {
				return nil, nil
			}
		} else {
			raw = s
		}
	} else if inner.Exists() {
		raw = inner.Raw
	} else {
		return nil, nil
	}

	var tmp struct {
		Markdown *dto.Markdown             `json:"markdown"`
		Keyboard *keyboard.MessageKeyboard `json:"keyboard"`
		Rows     []*keyboard.Row           `json:"rows"`
	}
	if err := json.Unmarshal([]byte(raw), &tmp); err != nil {
		filelog.Warnf("[onebot] 解析 markdown 段失败: %v", err)
		return nil, nil
	}
	if tmp.Markdown == nil {
		return nil, nil
	}

	kb := tmp.Keyboard
	if kb == nil && len(tmp.Rows) > 0 {
		kb = &keyboard.MessageKeyboard{Content: &keyboard.CustomKeyboard{Rows: tmp.Rows}}
	}
	if tmp.Markdown.TemplateID != 0 || tmp.Markdown.CustomTemplateID != "" {
		deprecatedTemplateOnce.Do(func() {
			filelog.Warnf("[onebot] markdown.template_id / custom_template_id 已被官方标注为废弃，建议改用原生 markdown(content)；本次仍按模板发送（此提示仅出现一次）")
		})
	}
	if strings.Contains(raw, `"click_limit"`) {
		deprecatedClickLimitOnce.Do(func() {
			filelog.Warnf("[onebot] keyboard 按钮 action.click_limit 已被官方废弃，已忽略该字段（此提示仅出现一次）")
		})
	}
	return tmp.Markdown, kb
}

// parseKeyboardSeg 解析独立 keyboard 段，支持以下 data 形式：
//   - {"id":"模板ID"}                                  短形式
//   - {"content":{"rows":[...]}} / {"rows":[...]}       长形式
//   - {"keyboard":{...}}                               与 markdown 段同名包裹
//   - {"data":"base64://..."} / {"data":{...}}         与 markdown 段相同的内嵌 JSON
func parseKeyboardSeg(data gjson.Result) (*keyboard.MessageKeyboard, string) {
	if inner := data.Get("data"); inner.Exists() {
		raw := inner.Raw
		if inner.Type == gjson.String {
			raw = inner.String()
			if strings.HasPrefix(raw, "base64://") {
				b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(raw, "base64://"))
				if err != nil {
					return nil, "data 不是有效的 base64"
				}
				raw = string(b)
			}
		}
		data = gjson.Parse(raw)
	}
	if k := data.Get("keyboard"); k.IsObject() {
		data = k
	}
	if strings.Contains(data.Raw, `"click_limit"`) {
		deprecatedClickLimitOnce.Do(func() {
			filelog.Warnf("[onebot] keyboard 按钮 action.click_limit 已被官方废弃，已忽略该字段（此提示仅出现一次）")
		})
	}
	var tmp struct {
		ID      string                   `json:"id"`
		Content *keyboard.CustomKeyboard `json:"content"`
		Rows    []*keyboard.Row          `json:"rows"`
	}
	if err := json.Unmarshal([]byte(data.Raw), &tmp); err != nil {
		return nil, "JSON 解析失败: " + err.Error()
	}
	kb := &keyboard.MessageKeyboard{ID: strings.TrimSpace(tmp.ID), Content: tmp.Content}
	if kb.Content == nil && len(tmp.Rows) > 0 {
		kb.Content = &keyboard.CustomKeyboard{Rows: tmp.Rows}
	}
	if kb.ID == "" && (kb.Content == nil || len(kb.Content.Rows) == 0) {
		return nil, "缺少 id 或 rows"
	}
	if kb.ID != "" && kb.Content != nil {
		return nil, "id（模板）与 content/rows（自定义）只能二选一"
	}
	return kb, ""
}

// parseCardSeg 解析 share/card 段为图文卡片（type=tuwen）。
// description 缺省取 content，pic_url 缺省取 image，再缺省用 title 兜底描述。
// 不合规（长度越界、非 https）时返回 nil 与原因，不做截断，避免静默改写内容。
func parseCardSeg(data gjson.Result) (*dto.MessageCard, string) {
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(data.Get(k).String()); v != "" {
				return v
			}
		}
		return ""
	}
	c := &dto.CardContent{
		Title:       pick("title"),
		Description: pick("description", "content", "desc"),
		URL:         pick("url"),
		PicURL:      pick("pic_url", "image"),
	}
	if c.Description == "" {
		c.Description = c.Title
	}
	if n := utf8.RuneCountInString(c.Title); n < 1 || n > 50 {
		return nil, fmt.Sprintf("title 长度须为 1-50 字符（当前 %d）", n)
	}
	if n := utf8.RuneCountInString(c.Description); n > 200 {
		return nil, fmt.Sprintf("description 长度须为 1-200 字符（当前 %d）", n)
	}
	for _, f := range []struct{ name, val string }{{"url", c.URL}, {"pic_url", c.PicURL}} {
		if !strings.HasPrefix(f.val, "https://") {
			return nil, fmt.Sprintf("%s 必须为 https 链接（当前 %q）", f.name, clip(f.val, 40))
		}
		if n := utf8.RuneCountInString(f.val); n > 1024 {
			return nil, fmt.Sprintf("%s 长度须 ≤1024 字符（当前 %d）", f.name, n)
		}
	}
	return &dto.MessageCard{Type: dto.CardTypeTuwen, Content: c}, ""
}

// 废弃字段告警只提示一次，避免刷屏
var (
	deprecatedTemplateOnce   sync.Once
	deprecatedClickLimitOnce sync.Once
)

// hasLeadingWindowsDrive Windows 下判断形如 "/C:/..." 的 URL Path 前缀
func hasLeadingWindowsDrive(p string) bool {
	return runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' &&
		((p[1] >= 'A' && p[1] <= 'Z') || (p[1] >= 'a' && p[1] <= 'z')) && p[2] == ':'
}

// resolveLocalMediaPath 解析 file:// URL 或本地绝对路径（兼容 Unix / Windows 盘符与百分号编码）
func resolveLocalMediaPath(src string) (string, bool) {
	if strings.HasPrefix(src, "file://") {
		if u, err := url.Parse(src); err == nil && u.Scheme == "file" {
			p := u.Path
			if unescaped, uerr := url.PathUnescape(p); uerr == nil {
				p = unescaped
			}
			if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
				if runtime.GOOS == "windows" && len(u.Host) == 2 && u.Host[1] == ':' {
					p = u.Host + p
				} else {
					p = "//" + u.Host + p
				}
			}
			if hasLeadingWindowsDrive(p) {
				p = p[1:]
			} else if runtime.GOOS != "windows" {
				for strings.HasPrefix(p, "//") {
					p = p[1:]
				}
			}
			return filepath.FromSlash(p), p != ""
		}
		p := strings.TrimPrefix(src, "file://")
		if unescaped, err := url.PathUnescape(p); err == nil {
			p = unescaped
		}
		if hasLeadingWindowsDrive(p) {
			p = p[1:]
		} else if runtime.GOOS != "windows" {
			for strings.HasPrefix(p, "//") {
				p = p[1:]
			}
		}
		return filepath.FromSlash(p), p != ""
	}
	if strings.HasPrefix(src, "/") || filepath.IsAbs(src) {
		return filepath.Clean(src), true
	}
	return "", false
}

// sensitiveBasenames 无论位于何处都禁止作为富媒体外发的框架配置文件名
var sensitiveBasenames = []string{
	"config.yml", "config.yml.bak", "plugin.yml", "idmap.db", "idmap.db.compact",
}

// isLocalPathBlocked 检查本地路径是否命中受保护的配置文件、数据库或管理目录（同时解析软链接防绕过）
func (c *Caller) isLocalPathBlocked(path string) bool {
	candidates := []string{filepath.Clean(path)}
	if abs, err := filepath.Abs(path); err == nil {
		candidates = append(candidates, filepath.Clean(abs))
		if real, rerr := filepath.EvalSymlinks(abs); rerr == nil {
			candidates = append(candidates, filepath.Clean(real))
		}
	} else if real, rerr := filepath.EvalSymlinks(path); rerr == nil {
		candidates = append(candidates, filepath.Clean(real))
	}

	c.mu.RLock()
	protected := append([]string(nil), c.protectedPaths...)
	c.mu.RUnlock()

	sep := string(filepath.Separator)
	samePath := func(a, b string) bool {
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	inDir := func(p, dir string) bool {
		prefix := dir
		if !strings.HasSuffix(prefix, sep) {
			prefix += sep
		}
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			return len(p) > len(prefix) && strings.EqualFold(p[:len(prefix)], prefix)
		}
		return strings.HasPrefix(p, prefix)
	}

	for _, cand := range candidates {
		base := filepath.Base(cand)
		for _, sb := range sensitiveBasenames {
			if strings.EqualFold(base, sb) {
				return true
			}
		}
		for _, prot := range protected {
			if samePath(cand, prot) || inDir(cand, prot) {
				return true
			}
		}
	}
	return false
}

// parseImageData 按 file/url 判别图片来源（base64://、http(s)、file://、本地绝对路径）并构造 OutImage
func (c *Caller) parseImageData(file, rawURL string) *OutImage {
	src := file
	if src == "" {
		src = rawURL
	}
	if src == "" {
		return nil
	}
	if strings.HasPrefix(src, "base64://") {
		return &OutImage{Base64: strings.TrimPrefix(src, "base64://")}
	}
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		return &OutImage{URL: src}
	}
	if localPath, ok := resolveLocalMediaPath(src); ok {
		return c.readLocalImage(localPath)
	}
	if rawURL != "" && (strings.HasPrefix(rawURL, "http://") || strings.HasPrefix(rawURL, "https://")) {
		return &OutImage{URL: rawURL}
	}
	return nil
}

// readLocalImage 读取本地图片文件并 base64 编码（走 FileData 直传，无需图床）
func (c *Caller) readLocalImage(path string) *OutImage {
	if c.isLocalPathBlocked(path) {
		filelog.Errorf("[onebot] 拒绝读取受保护的本地文件: %s", path)
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		filelog.Errorf("[onebot] 读取本地图片失败 %s: %v", path, err)
		return nil
	}
	return &OutImage{Base64: base64.StdEncoding.EncodeToString(data)}
}

// parseMediaData 解析视频/语音/文件段的来源（base64://、http(s)、file://、本地绝对路径）为 OutMedia。
// name 为下游显式文件名，缺省时从 URL/路径的 basename 兜底（供 file_type=4 透传/分片上传）。
func (c *Caller) parseMediaData(file, rawURL, name string) *OutMedia {
	src := file
	if src == "" {
		src = rawURL
	}
	if src == "" {
		return nil
	}
	m := &OutMedia{FileName: name}
	if strings.HasPrefix(src, "base64://") {
		m.Base64 = strings.TrimPrefix(src, "base64://")
		return m
	}
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		m.URL = src
		if m.FileName == "" {
			m.FileName = fileNameFromURL(src)
		}
		return m
	}
	if localPath, ok := resolveLocalMediaPath(src); ok {
		if c.isLocalPathBlocked(localPath) {
			filelog.Errorf("[onebot] 拒绝读取受保护的本地文件: %s", localPath)
			return nil
		}
		data, err := os.ReadFile(localPath)
		if err != nil {
			filelog.Errorf("[onebot] 读取本地富媒体失败 %s: %v", localPath, err)
			return nil
		}
		m.Base64 = base64.StdEncoding.EncodeToString(data)
		if m.FileName == "" {
			m.FileName = filepath.Base(localPath)
		}
		return m
	}
	if rawURL != "" && (strings.HasPrefix(rawURL, "http://") || strings.HasPrefix(rawURL, "https://")) {
		m.URL = rawURL
		if m.FileName == "" {
			m.FileName = fileNameFromURL(rawURL)
		}
		return m
	}
	return nil
}

// fileNameFromURL 从 URL 路径尾段取文件名（去掉 query），无法判定时返回空串
func fileNameFromURL(u string) string {
	s := u
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimRight(s, "/")
	base := s[strings.LastIndex(s, "/")+1:]
	if base == "" || !strings.Contains(base, ".") {
		return ""
	}
	return base
}

// parseCQParams 解析 ",k=v,k=v" 为 map（值做 CQ 反转义）。
// 多余的逗号会跳过，参数名两边的空格会去掉
func parseCQParams(s string) map[string]string {
	m := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(part, "="); ok {
			if k = strings.TrimSpace(k); k != "" {
				m[k] = cqUnescape(v)
			}
		}
	}
	return m
}

// mustJSON 把字符串 map 序列化为 JSON（供 CQ 段参数转 gjson 复用 addSeg 逻辑）
func mustJSON(m map[string]string) string {
	b, _ := json.Marshal(m)
	return string(b)
}

// HandleRequest 解析 WS 动作请求并返回 JSON 响应（按无额外权限的连接处理）
func (c *Caller) HandleRequest(payload []byte) []byte {
	return c.handleScopedRequest(payload, requestScope{})
}

// handleScopedRequest 解析 WS 动作请求并返回 JSON 响应；scope 为发起请求的连接权限
func (c *Caller) handleScopedRequest(payload []byte, scope requestScope) []byte {
	j := gjson.ParseBytes(payload)
	action := strings.TrimSuffix(j.Get("action").Str, "_async")
	params := j.Get("params")
	if filelog.Enabled() && !c.isPluginAction(action) {
		filelog.WriteFile([]byte(filelog.FormatInfo(fmt.Sprintf(
			"[onebot] action=%s params=%s echo=%v",
			action, sanitizeParamsForLog(params.Raw), j.Get("echo").Value(),
		))))
	}
	ret := c.callScoped(action, params, scope)
	if echo := j.Get("echo"); echo.Exists() {
		ret["echo"] = json.RawMessage(echo.Raw) // 原样返回，数字 echo 不丢精度
	}
	b, _ := json.Marshal(ret)
	return b
}
