// Package qq 负责与 QQ 官方机器人上游的连接：基于内化的 botgo 完成鉴权、
// 按配置订阅事件并维持分片 WebSocket（client.go），把上游事件交给 onebot
// 转换器；同时实现 OneBot 动作所需的消息发送/撤回/上传等出站能力（sender.go）。
package qq

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"goqbot/internal/botgo"
	"goqbot/internal/botgo/dto"
	"goqbot/internal/botgo/errs"
	"goqbot/internal/botgo/event"
	"goqbot/internal/botgo/openapi"
	"goqbot/internal/botgo/sessions/manager"
	"goqbot/internal/botgo/token"
	"goqbot/internal/botgo/websocket"

	"goqbot/internal/config"
	"goqbot/internal/filelog"
	"goqbot/internal/idmap"
	"goqbot/internal/onebot"
)

// Client 上游 QQ 官方机器人连接
type Client struct {
	cfg           *config.QQConfig  // QQ 凭据与连接选项
	debug         bool              // true=打印原始报文等调试日志
	ids           *idmap.Store      // openid<->数字 id 映射，传给转换器/发送器
	conv          *onebot.Converter // 上游事件 -> OneBot 事件的转换器
	caller        *onebot.Caller    // OneBot 动作调用器，启动时注入 sender/网关查询器/昵称
	api           openapi.OpenAPI   // QQ 官方 openapi 客户端，用于互动事件自动回执
	cancel        context.CancelFunc
	action        string        // IP 被拒策略：stop / retry / exit
	retryInterval time.Duration // retry 策略下的等待间隔
	fatalCh       chan struct{} // exit 策略下通知 main 退出
	fatalOnce     sync.Once     // 保证 fatalCh 仅关闭一次

	mu         sync.RWMutex        // 保护下列可变字段
	botName    string              // READY 后的机器人用户名
	ready      bool                // 是否已完成 READY
	wsClient   websocket.WebSocket // 当前存活的 WS 连接（供 onIPReject / Stop 关闭）
	ipRejected bool                // stop 策略：永久停止重连
	halted     bool                // 鉴权被永久拒绝（封禁/下架）时停止重连
	lastIPLog  time.Time           // 日志节流：避免 retry 下刷屏
	gw         gatewayInfo         // 最近一次查到的接入点信息，连上时汇总显示
	lostAt     time.Time           // 连接断开的时间，恢复后用来显示中断了多久
	wg         sync.WaitGroup      // 等待后台连接协程退出
}

// isScheduledReconnect QQ 定期要求换连接（op 7 Reconnect，code 9000），属于正常现象，之后会恢复会话
func isScheduledReconnect(err error) bool {
	if err == nil {
		return false
	}
	e := errs.Error(err)
	return e != nil && e.Code() == errs.CodeNeedReConnect
}

// onResumed 断线后恢复会话成功
func (c *Client) onResumed() {
	c.mu.Lock()
	lost := c.lostAt
	c.lostAt = time.Time{}
	c.mu.Unlock()
	if lost.IsZero() {
		log.Printf("[qq] 已恢复连接")
		return
	}
	log.Printf("[qq] 已恢复连接（中断 %s，期间的消息会补发）", humanSeconds(uint32(time.Since(lost).Seconds())))
}

// gatewayInfo /gateway/bot 返回的接入点、建议分片数和连接次数（WS 连接频控）
type gatewayInfo struct {
	shards         uint32 // QQ 建议的分片数
	remaining      uint32 // 剩余可用的连接次数
	total          uint32 // 连接次数总额
	resetAfter     uint32 // 多少秒后重置
	maxConcurrency uint32 // 最大并发
}

// humanSeconds 秒数换成「N 天」「N 小时」「N 分钟」
func humanSeconds(s uint32) string {
	switch {
	case s >= 86400:
		return fmt.Sprintf("%d 天", s/86400)
	case s >= 3600:
		return fmt.Sprintf("%d 小时", s/3600)
	case s >= 60:
		return fmt.Sprintf("%d 分钟", s/60)
	}
	return fmt.Sprintf("%d 秒", s)
}

// NewClient 创建 QQ 客户端
func NewClient(cfg *config.QQConfig, ids *idmap.Store, conv *onebot.Converter, caller *onebot.Caller, debug bool) *Client {
	action := cfg.IPRejectAction
	if action == "" {
		action = "stop"
	}
	interval := time.Duration(cfg.IPRejectRetryInterval) * time.Second
	if interval < 5*time.Second {
		interval = 60 * time.Second
	}
	return &Client{
		cfg:           cfg,
		ids:           ids,
		conv:          conv,
		caller:        caller,
		debug:         debug,
		action:        action,
		retryInterval: interval,
		fatalCh:       make(chan struct{}),
	}
}

// Fatal 返回 exit 策略下的退出通知通道（关闭即表示应优雅退出进程）
func (c *Client) Fatal() <-chan struct{} {
	return c.fatalCh
}

// Start 启动 QQ 连接（真正非阻塞：鉴权刷新与重试均在后台进行，不阻塞主程序、信号监听与 WebUI 启动）
func (c *Client) Start(ctx context.Context) error {
	if c.cfg.Disabled || c.cfg.AppID == "" || c.cfg.AppSecret() == "" {
		filelog.Warnf("[qq] 没有填写 qq.app_id / qq.client_secret（或 qq.disabled 为 true），不连接 QQ")
		return nil
	}
	if c.cfg.AppID == "your_app_id" || c.cfg.AppSecret() == "your_secret" {
		filelog.Warnf("[qq] qq.app_id / qq.client_secret 仍是模板占位值，请修改为真实凭据后重启（当前不连接 QQ）")
		return nil
	}

	credentials := &token.QQBotCredentials{
		AppID:     c.cfg.AppID,
		AppSecret: c.cfg.AppSecret(),
	}
	tokenSource := token.NewQQBotTokenSource(credentials)
	runCtx, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	c.cancel = cancel
	c.mu.Unlock()

	var api openapi.OpenAPI
	if c.cfg.Sandbox {
		api = botgo.NewSandboxOpenAPI(c.cfg.AppID, tokenSource)
	} else {
		api = botgo.NewOpenAPI(c.cfg.AppID, tokenSource)
	}
	// 默认 5s 对富媒体上传（base64 大体积 body + 服务端转存）过短，会 context deadline exceeded；
	// 调大到 60s。文本等小请求正常仍毫秒级返回，不受影响。
	api = api.WithTimeout(60 * time.Second)

	// 保存 openapi，供互动事件自动回执使用
	c.api = api

	// 注入发送通道
	c.caller.SetSender(newSender(api, c.ids))

	// 注入 /gateway/bot 查询器（供 get_gateway 动作查询 ws 剩余连接次数）
	c.caller.SetGatewayQuerier(func(ctx context.Context) (*onebot.GatewayInfo, error) {
		ap, err := api.WS(ctx, nil, "")
		if err != nil {
			return nil, err
		}
		return &onebot.GatewayInfo{
			URL:            ap.URL,
			Shards:         ap.Shards,
			Total:          ap.SessionStartLimit.Total,
			Remaining:      ap.SessionStartLimit.Remaining,
			ResetAfter:     ap.SessionStartLimit.ResetAfter,
			MaxConcurrency: ap.SessionStartLimit.MaxConcurrency,
			Fallback:       ap.Fallback,
		}, nil
	})

	intent := c.registerHandlers()
	filelog.Debugf("[qq] 订阅 intent=%d (shard %d/%d)", intent, c.cfg.ShardID, c.cfg.ShardCount)
	filelog.Debugf("[qq] IP 白名单被拒策略: %s，重试间隔 %d 秒", c.action, int(c.retryInterval/time.Second))
	log.Printf("[qq] 正在连接 QQ（分片 %d/%d）...", c.cfg.ShardID+1, c.cfg.ShardCount)

	websocket.OnResumed = c.onResumed
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.run(runCtx, api, tokenSource, intent)
	}()
	return nil
}

// run 先完成初始 AccessToken 获取并启动后台刷新，随后进入分片连接循环
func (c *Client) run(ctx context.Context, api openapi.OpenAPI, tokenSource oauth2.TokenSource, intent dto.Intent) {
	onFatal := func(e error) { c.onIPReject("token-refresh", e) }
	tokenWait := gatewayRetryMin
	for {
		if ctx.Err() != nil || c.isStopped() {
			return
		}
		err := token.StartRefreshAccessToken(ctx, tokenSource, onFatal)
		if err == nil {
			break
		}
		if errs.IsIPWhitelistRejected(err) {
			c.onIPReject("token-init", err)
			if c.action != "retry" {
				// stop/exit 已由 onIPReject 处理（exit 靠 fatalCh 让 main 优雅退出）
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(c.retryInterval):
			}
			continue
		}
		filelog.Errorf("[qq] 获取 AccessToken 失败，%d 秒后重试（请检查网络或 app_id / client_secret）: %v", int(tokenWait/time.Second), err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(tokenWait):
		}
		tokenWait = min(tokenWait*2, gatewayRetryMax)
	}
	c.runShard(ctx, api, tokenSource, intent)
}

// onIPReject 处理 IP 白名单拒绝(11298)：打日志并按策略 stop/retry/exit 处置。
func (c *Client) onIPReject(where string, err error) {
	c.mu.Lock()
	// retry 下节流日志，避免刷屏（同策略间隔内最多打一次）
	throttle := c.action == "retry" && !c.lastIPLog.IsZero() && time.Since(c.lastIPLog) < c.retryInterval
	if !throttle {
		c.lastIPLog = time.Now()
	}
	ws := c.wsClient
	c.mu.Unlock()

	if !throttle {
		filelog.Errorf("[qq] 当前服务器公网 IP 不在 QQ 开放平台白名单，接口被拒绝(11298) where=%s: %v", where, err)
		filelog.Errorf("[qq] 请将本机公网 IP 加入白名单后处理（获取 IP: curl https://api.ipify.org）；当前策略=%s", c.action)
	}

	// 关闭存活 WS（三种策略都需要结束本次连接）
	if ws != nil {
		func() {
			defer func() { _ = recover() }()
			ws.Close()
		}()
		c.mu.Lock()
		if c.wsClient == ws {
			c.wsClient = nil
		}
		c.mu.Unlock()
	}

	switch c.action {
	case "retry":
		// 不取消、不置 ipRejected；由 runShard / Start 等待后重试
		if !throttle {
			filelog.Warnf("[qq] 将在 %d 秒后重试连接", int(c.retryInterval/time.Second))
		}
	case "exit":
		c.mu.Lock()
		c.ipRejected = true
		cancel := c.cancel
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		c.fatalOnce.Do(func() { close(c.fatalCh) })
		filelog.Errorf("[qq] 策略为 exit，即将关闭框架")
	default: // stop
		c.mu.Lock()
		c.ipRejected = true
		cancel := c.cancel
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		filelog.Errorf("[qq] 已停止 QQ 上游连接与重连（策略=stop），OneBot 下游保持；加白名单后请重启")
	}
}

// isStopped 是否已永久停止重连（IP 白名单 stop/exit 或账号被封禁/下架）
func (c *Client) isStopped() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ipRejected || c.halted
}

// Stop 停止 QQ 连接：取消上下文、主动断开存活的 WS 连接并等待后台协程完全退出
func (c *Client) Stop() {
	c.mu.Lock()
	cancel := c.cancel
	ws := c.wsClient
	c.wsClient = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if ws != nil {
		func() {
			defer func() { _ = recover() }()
			ws.Close()
		}()
	}
	c.wg.Wait()
}

// autoAckInteraction 异步回执互动事件（code=0 表示已收到），
// 避免 QQ 客户端因未回应而一直 loading 直至超时。插件仍可再用 put_interaction 覆盖回执码。
func (c *Client) autoAckInteraction(interactionID string) {
	if c.api == nil || interactionID == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := c.api.PutInteraction(ctx, interactionID, `{"code":0}`); err != nil {
			filelog.Warnf("[qq] 互动事件自动回执失败 id=%s: %v", interactionID, err)
		}
	}()
}

// registerHandlers 按 text_intent 注册 botgo handler 并推导 intent
func (c *Client) registerHandlers() dto.Intent {
	ready := event.ReadyHandler(func(_ *dto.WSPayload, data *dto.WSReadyData) {
		c.mu.Lock()
		c.botName = data.User.Username
		c.ready = true
		c.lostAt = time.Time{}
		c.mu.Unlock()
		c.caller.SetNickname(data.User.Username)
		if c.conv != nil {
			c.conv.SetBotIdentity(data.User.ID, data.User.Username)
		}
		c.logConnected(data.User.Username)
		filelog.Debugf("[qq] 机器人 openid %s，session_id %s", data.User.ID, data.SessionID)
	})
	errNotify := event.ErrorNotifyHandler(func(err error) {
		if isScheduledReconnect(err) {
			filelog.Debugf("[qq] WebSocket: %v", err)
			return
		}
		filelog.Errorf("[qq] WebSocket 错误: %v", err)
	})

	// Ready / ErrorNotify 始终注册（不影响 intent）
	handlers := []interface{}{ready, errNotify}

	for _, name := range c.cfg.TextIntent {
		switch name {
		case "ReadyHandler", "ErrorNotifyHandler":
			// 已默认注册
		case "GroupATMessageEventHandler":
			handlers = append(handlers, event.GroupATMessageEventHandler(
				func(p *dto.WSPayload, data *dto.WSGroupATMessageData) error {
					if c.debug && p != nil {
						log.Printf("[qq] 群@原始报文: %s", string(p.RawMessage))
					}
					c.conv.Group((*dto.Message)(data))
					return nil
				}))
		case "GroupMessageEventHandler":
			handlers = append(handlers, event.GroupMessageEventHandler(
				func(p *dto.WSPayload, data *dto.WSGroupMessageData) error {
					if c.debug && p != nil {
						log.Printf("[qq] 群全量原始报文: %s", string(p.RawMessage))
					}
					c.conv.GroupAll((*dto.Message)(data))
					return nil
				}))
		case "C2CMessageEventHandler":
			handlers = append(handlers, event.C2CMessageEventHandler(
				func(_ *dto.WSPayload, data *dto.WSC2CMessageData) error {
					c.conv.C2C((*dto.Message)(data))
					return nil
				}))
		case "C2CFriendEventHandler":
			handlers = append(handlers, event.C2CFriendEventHandler(
				func(p *dto.WSPayload, data *dto.WSC2CFriendData) error {
					if p != nil {
						data.EventID = p.EventID // FRIEND_ADD 的外层 id 可作被动 event_id
					}
					if p != nil && p.Type == dto.EventC2CFriendAdd {
						c.conv.FriendAdd(data)
					} else {
						c.conv.FriendDel(data)
					}
					return nil
				}))
		case "GroupAddRobotEventHandler":
			handlers = append(handlers, event.GroupAddRobotEventHandler(
				func(p *dto.WSPayload, data *dto.WSGroupRobotData) error {
					if p != nil {
						data.EventID = p.EventID // GROUP_ADD_ROBOT 的外层 id 可作被动 event_id
					}
					c.conv.GroupAddRobot(data)
					return nil
				}))
		case "GroupDelRobotEventHandler":
			handlers = append(handlers, event.GroupDelRobotEventHandler(
				func(_ *dto.WSPayload, data *dto.WSGroupRobotData) error {
					c.conv.GroupDelRobot(data)
					return nil
				}))
		case "GroupMsgRejectEventHandler":
			handlers = append(handlers, event.GroupMsgRejectEventHandler(
				func(_ *dto.WSPayload, data *dto.WSGroupRobotData) error {
					c.conv.GroupMsgReject(data)
					return nil
				}))
		case "GroupMsgReceiveEventHandler":
			handlers = append(handlers, event.GroupMsgReceiveEventHandler(
				func(p *dto.WSPayload, data *dto.WSGroupRobotData) error {
					if p != nil {
						data.EventID = p.EventID // GROUP_MSG_RECEIVE 的外层 id 可作被动 event_id
					}
					c.conv.GroupMsgReceive(data)
					return nil
				}))
		case "GroupJoinRequestEventHandler":
			handlers = append(handlers, event.GroupJoinRequestEventHandler(
				func(_ *dto.WSPayload, data *dto.WSGroupJoinRequestData) error {
					c.conv.GroupJoinRequest(data)
					return nil
				}))
		case "GroupMemberEventHandler":
			handlers = append(handlers, event.GroupMemberEventHandler(
				func(p *dto.WSPayload, data *dto.WSGroupMemberData) error {
					if c.debug && p != nil {
						log.Printf("[qq] 群成员进退原始报文: %s", string(p.RawMessage))
					}
					if p != nil && p.Type == dto.EventGroupMemberAdd {
						c.conv.GroupMemberAdd(data)
					} else {
						c.conv.GroupMemberRemove(data)
					}
					return nil
				}))
		case "C2CMsgRejectEventHandler":
			handlers = append(handlers, event.C2CMsgRejectEventHandler(
				func(_ *dto.WSPayload, data *dto.WSC2CManageData) error {
					c.conv.C2CMsgReject(data)
					return nil
				}))
		case "C2CMsgReceiveEventHandler":
			handlers = append(handlers, event.C2CMsgReceiveEventHandler(
				func(p *dto.WSPayload, data *dto.WSC2CManageData) error {
					if p != nil {
						data.EventID = p.EventID // C2C_MSG_RECEIVE 的外层 id 可作被动 event_id
					}
					c.conv.C2CMsgReceive(data)
					return nil
				}))
		case "InteractionHandler", "InteractionEventHandler":
			handlers = append(handlers, event.InteractionEventHandler(
				func(p *dto.WSPayload, data *dto.WSInteractionData) error {
					// 外层 payload.id 才是发被动消息用的 event_id；内层 data.ID 仅用于 PUT 回执
					if p != nil && data.EventID == "" {
						data.EventID = p.EventID
					}
					// 自动回执互动事件，否则 QQ 客户端会一直转圈直到超时（请求第三方失败）
					c.autoAckInteraction(data.ID)
					c.conv.Interaction(data)
					return nil
				}))
		case "ATMessageEventHandler":
			handlers = append(handlers, event.ATMessageEventHandler(
				func(_ *dto.WSPayload, data *dto.WSATMessageData) error {
					log.Printf("[qq] 频道@消息(本期不转换): id=%s", data.ID)
					return nil
				}))
		case "DirectMessageEventHandler":
			handlers = append(handlers, event.DirectMessageEventHandler(
				func(_ *dto.WSPayload, data *dto.WSDirectMessageData) error {
					log.Printf("[qq] 频道私信(本期不转换): id=%s", data.ID)
					return nil
				}))
		default:
			filelog.Warnf("[qq] 未知 text_intent 条目，忽略: %s", name)
		}
	}

	intent := event.RegisterHandlers(handlers...)
	if override, ok := c.cfg.IntentOverride(); ok {
		log.Printf("[qq] 使用 intents 硬覆盖: %d", override)
		return override
	}
	return intent
}

// runShard 单分片启动器：拿接入点后按 shard 配置连接，断线重连；
// IP 白名单被拒时按策略 stop/retry/exit 处置。
func (c *Client) runShard(ctx context.Context, api openapi.OpenAPI, ts oauth2.TokenSource, intent dto.Intent) {
	var session dto.Session
	sessionReady := false
	// 获取接入点失败（断网、DNS 解析失败、休眠唤醒后网络未就绪等）时的重试等待：3s 起每次翻倍，最多 60s
	gatewayWait := gatewayRetryMin

	for {
		if ctx.Err() != nil || c.isStopped() {
			return
		}

		wsAP, err := api.WS(ctx, nil, "")
		if err != nil {
			if errs.IsIPWhitelistRejected(err) {
				c.onIPReject("gateway", err)
				if c.action != "retry" {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(c.retryInterval):
				}
				sessionReady = false
				continue
			}
			filelog.Errorf("[qq] 获取 WebSocket 接入点失败，%d 秒后重试: %v", int(gatewayWait/time.Second), err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(gatewayWait):
			}
			gatewayWait = min(gatewayWait*2, gatewayRetryMax)
			continue
		}
		gatewayWait = gatewayRetryMin
		c.mu.Lock()
		c.gw = gatewayInfo{
			shards: wsAP.Shards, remaining: wsAP.SessionStartLimit.Remaining, total: wsAP.SessionStartLimit.Total,
			resetAfter: wsAP.SessionStartLimit.ResetAfter, maxConcurrency: wsAP.SessionStartLimit.MaxConcurrency,
		}
		c.mu.Unlock()
		filelog.Debugf("[qq] WebSocket 接入点: url=%s shards=%d", wsAP.URL, wsAP.Shards)
		filelog.Debugf("[qq] WS 连接频控(/gateway/bot): 剩余 %d/%d 次, %d 秒后重置, 最大并发 %d",
			wsAP.SessionStartLimit.Remaining, wsAP.SessionStartLimit.Total,
			wsAP.SessionStartLimit.ResetAfter, wsAP.SessionStartLimit.MaxConcurrency)
		if !sessionReady {
			session = dto.Session{
				URL:         wsAP.URL,
				TokenSource: ts,
				Intent:      intent,
				LastSeq:     0,
				Shards: dto.ShardConfig{
					ShardID:    c.cfg.ShardID,
					ShardCount: c.cfg.ShardCount,
				},
			}
			sessionReady = true
		} else {
			// 重连时刷新接入点 URL（session id/seq 保留，除非被清）
			session.URL = wsAP.URL
		}

		c.connectOnce(ctx, &session)
		if ctx.Err() != nil || c.isStopped() {
			return
		}
		wait := 3 * time.Second
		if c.action == "retry" {
			// 若刚因 IP 被拒关闭连接，用配置的重试间隔；否则普通断线仍用 3s
			c.mu.RLock()
			recentIP := !c.lastIPLog.IsZero() && time.Since(c.lastIPLog) < c.retryInterval
			c.mu.RUnlock()
			if recentIP {
				wait = c.retryInterval
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// 获取 WebSocket 接入点失败后的重试等待范围
const (
	gatewayRetryMin = 3 * time.Second
	gatewayRetryMax = time.Minute
)

// connectOnce 执行一次连接生命周期，结束后由 runShard 决定是否重连
func (c *Client) connectOnce(ctx context.Context, session *dto.Session) {
	defer func() {
		if r := recover(); r != nil {
			filelog.Errorf("[qq] 连接过程中发生 panic: %v", r)
		}
		c.mu.Lock()
		c.wsClient = nil
		c.mu.Unlock()
	}()
	wsClient := websocket.ClientImpl.New(*session)
	if err := wsClient.Connect(); err != nil {
		if ctx.Err() == nil {
			filelog.Errorf("[qq] 连接失败: %v", err)
		}
		return
	}
	// 仅在连接成功后登记；若期间已收到退出信号则立即关闭返回，避免泄漏存活连接
	c.mu.Lock()
	if ctx.Err() != nil || c.ipRejected || c.halted {
		c.mu.Unlock()
		wsClient.Close()
		return
	}
	c.wsClient = wsClient
	c.mu.Unlock()
	var err error
	if session.ID != "" {
		err = wsClient.Resume()
	} else {
		err = wsClient.Identify()
	}
	if err != nil {
		filelog.Errorf("[qq] 发送鉴权或恢复会话请求失败: %v", err)
		wsClient.Close()
		return
	}
	if err = wsClient.Listening(); err != nil {
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		c.lostAt = time.Now()
		c.mu.Unlock()
		if isScheduledReconnect(err) {
			log.Printf("[qq] QQ 要求定期更换连接，正在恢复会话...")
		} else {
			filelog.Warnf("[qq] 与 QQ 的连接断开了：%v，正在重连", err)
		}
		// Listening 因 IP 被拒关闭时也会到这里
		if errs.IsIPWhitelistRejected(err) {
			c.onIPReject("ws-listen", err)
		}
		cur := wsClient.Session()
		if manager.CanNotResume(err) {
			cur.ID = ""
			cur.LastSeq = 0
		}
		if manager.CanNotIdentify(err) {
			filelog.Errorf("[qq] 无法重新鉴权（可能被封禁/下架），停止该分片重连")
			cur.ID = ""
			cur.LastSeq = 0
			c.mu.Lock()
			c.halted = true
			cancel := c.cancel
			c.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		}
		*session = *cur
	}
}

// BotName 返回机器人用户名
func (c *Client) BotName() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.botName
}

// logConnected 连上 QQ 时的一行概况：机器人、分片、连接次数；分片不够或连接次数快用完时另外警告
func (c *Client) logConnected(botName string) {
	c.mu.RLock()
	gw := c.gw
	c.mu.RUnlock()
	quota := ""
	if gw.total > 0 {
		quota = fmt.Sprintf("，连接次数剩余 %d/%d（%s后重置）", gw.remaining, gw.total, humanSeconds(gw.resetAfter))
	}
	log.Printf("[qq] 已连接 QQ：机器人「%s」，self_id %d，分片 %d/%d%s",
		botName, c.cfg.SelfID, c.cfg.ShardID+1, c.cfg.ShardCount, quota)
	if gw.shards > c.cfg.ShardCount {
		filelog.Warnf("[qq] QQ 建议使用 %d 个分片，当前只配置了 %d 个（qq.shard_count），机器人所在的群较多时可能收不全消息", gw.shards, c.cfg.ShardCount)
	}
	if gw.total > 0 && gw.remaining*10 < gw.total {
		filelog.Warnf("[qq] QQ 连接次数只剩 %d/%d，%s后重置；用完后在重置前无法再连上 QQ，请避免频繁重启", gw.remaining, gw.total, humanSeconds(gw.resetAfter))
	}
}

// Ready 是否已完成 READY
func (c *Client) Ready() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ready
}

// Online 当前是否连着 QQ：完成过 READY，并且 WebSocket 连接还在（断线重连期间为 false）
func (c *Client) Online() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ready && c.wsClient != nil
}
