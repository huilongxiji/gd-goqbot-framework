// Package client 默认的 websocket client 实现。
package client

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	wss "github.com/gorilla/websocket" // 是一个流行的 websocket 客户端，服务端实现
	"goqbot/internal/botgo/dto"
	"goqbot/internal/botgo/errs"
	"goqbot/internal/botgo/event"
	"goqbot/internal/botgo/log"
	"goqbot/internal/botgo/token"
	"goqbot/internal/botgo/websocket"
)

// DefaultQueueSize 监听队列的缓冲长度
const DefaultQueueSize = 10000

// heartbeatMissLimit 连续这么多个心跳周期收不到服务端任何消息（含心跳回包），即判定连接已失效并主动断开重连。
// 不依赖系统 TCP 超时：网络被静默断开时，系统层面往往要好几分钟才报错，期间的消息全部丢失。
const heartbeatMissLimit = 2

// tokenFieldRE 匹配鉴权报文里的 token 字段，用于日志脱敏
var tokenFieldRE = regexp.MustCompile(`"token":"([^"]{0,10})[^"]*"`)

// Setup 依赖注册
func Setup() {
	websocket.Register(&Client{})
}

// New 新建一个连接对象
func (c *Client) New(session dto.Session) websocket.WebSocket {
	return &Client{
		messageQueue:    make(messageChan, DefaultQueueSize),
		session:         &session,
		closeChan:       make(closeErrorChan, 10),
		heartBeatTicker: time.NewTicker(60 * time.Second), // 先给一个默认 ticker，在收到 hello 包之后，会 reset
	}
}

// Client websocket 连接客户端
type Client struct {
	version         int
	conn            *wss.Conn
	messageQueue    messageChan
	session         *dto.Session
	user            *dto.WSUser
	closeChan       closeErrorChan
	heartBeatTicker *time.Ticker // 用于维持定时心跳

	mu                sync.Mutex   // 保护 session 可变字段（ID / LastSeq / Shards）
	writeMu           sync.Mutex   // 串行化 conn.WriteMessage，防止心跳与业务写并发冲突
	closeOnce         sync.Once    // 保证 Close 幂等，避免外部主动断连与 defer Close 重复关闭
	heartbeatInterval atomic.Int64 // hello 下发的心跳间隔（纳秒），0=尚未收到 hello
	lastRecv          atomic.Int64 // 最近一次收到服务端消息的时间（UnixNano）
}

type messageChan chan *dto.WSPayload
type closeErrorChan chan error

// Connect 连接到 websocket
func (c *Client) Connect() error {
	if c.session.URL == "" {
		return errs.ErrURLInvalid
	}

	var err error
	c.conn, _, err = wss.DefaultDialer.Dial(c.session.URL, nil)
	if err != nil {
		log.Errorf("%s, connect err: %v", c.session, err)
		return err
	}
	log.Infof("%s, url %s, connected", c.session, c.session.URL)

	return nil
}

// Listening 开始监听，会阻塞进程，内部会从事件队列不断的读取事件，解析后投递到注册的 event handler，如果读取消息过程中发生错误，会循环
// 定时心跳也在这里维护
func (c *Client) Listening() error {
	defer c.Close()
	// reading message
	go c.readMessageToQueue()
	// read message from queue and handle,in goroutine to avoid business logic block closeChan and heartBeatTicker
	go c.listenMessageAndHandle()

	// 接收 resume signal
	resumeSignal := make(chan os.Signal, 1)
	if websocket.ResumeSignal >= syscall.SIGHUP {
		signal.Notify(resumeSignal, websocket.ResumeSignal)
		defer signal.Stop(resumeSignal)
	}

	// handler message
	for {
		select {
		case <-resumeSignal: // 使用信号量控制连接立即重连
			log.Infof("%s, received resumeSignal signal", c.sessionInfo())
			return errs.ErrNeedReConnect
		case err := <-c.closeChan:
			// 关闭连接的错误码 https://bot.q.qq.com/wiki/develop/api/gateway/error/error.html
			log.Errorf("%s Listening stop. err is %v", c.sessionInfo(), err)
			// 不能够 identify 的错误
			if wss.IsCloseError(err, errs.WSCodeBackendBotOffline, errs.WSCodeBackendBotBanned) {
				err = errs.New(errs.CodeConnCloseCantIdentify, err.Error())
			}
			// accessToken过期：先清除本地缓存再拉取新 token
			if wss.IsCloseError(err, errs.WSCodeBackendAuthenticationFail) {
				token.InvalidateToken(c.session.TokenSource)
				_, _ = c.session.TokenSource.Token()
			}
			// 这里用 UnexpectedCloseError，如果有需要排除在外的 close error code，可以补充在第二个参数上
			// 4009: session time out, 发了 reconnect 之后马上关闭连接时候的错误码，这个是允许 resumeSignal 的
			if wss.IsUnexpectedCloseError(err, errs.WSCodeBackendSessionTimeOut) {
				err = errs.New(errs.CodeConnCloseCantResume, err.Error())
			}
			if event.DefaultHandlers.ErrorNotify != nil {
				// 通知到使用方错误
				event.DefaultHandlers.ErrorNotify(err)
			}
			return err
		case <-c.heartBeatTicker.C:
			if c.heartbeatTimedOut() {
				// 关闭底层连接，读协程随即报错并经 closeChan 走正常的断线重连（Resume）流程
				log.Warnf("%s %d 个心跳周期内未收到服务端任何消息，判定连接已失效，主动断开重连", c.sessionInfo(), heartbeatMissLimit)
				_ = c.conn.Close()
				continue
			}
			log.Debugf("%s listened heartBeat", c.sessionInfo())
			heartBeatEvent := &dto.WSPayload{
				WSPayloadBase: dto.WSPayloadBase{
					OPCode: dto.WSHeartbeat,
				},
				Data: c.loadSeq(),
			}
			// 不处理错误，Write 内部会处理，如果发生发包异常，会通知主协程退出
			_ = c.Write(heartBeatEvent)
		}
	}
}

// heartbeatTimedOut 是否已连续 heartbeatMissLimit 个心跳周期没有收到服务端任何消息
func (c *Client) heartbeatTimedOut() bool {
	interval := time.Duration(c.heartbeatInterval.Load())
	last := c.lastRecv.Load()
	if interval <= 0 || last == 0 {
		return false
	}
	return time.Since(time.Unix(0, last)) > interval*heartbeatMissLimit+5*time.Second
}

// maskToken 日志脱敏：鉴权报文里的 token 只保留前 10 个字符（含 "QQBot " 前缀）
func maskToken(s string) string {
	return tokenFieldRE.ReplaceAllString(s, `"token":"${1}***"`)
}

// notifyClose 非阻塞投递关闭错误，避免 Listening 退出后发送协程卡住
func (c *Client) notifyClose(err error) {
	select {
	case c.closeChan <- err:
	default:
	}
}

// Write 往 ws 写入数据
func (c *Client) Write(message *dto.WSPayload) error {
	m, _ := json.Marshal(message)
	log.Infof("%s write %s message, %v", c.sessionInfo(), dto.OPMeans(message.OPCode), maskToken(string(m)))

	c.writeMu.Lock()
	err := c.conn.WriteMessage(wss.TextMessage, m)
	c.writeMu.Unlock()
	if err != nil {
		log.Errorf("%s WriteMessage failed, %v", c.sessionInfo(), err)
		c.notifyClose(err)
		return err
	}
	return nil
}

// Resume 重连
func (c *Client) Resume() error {
	tk, err := c.session.TokenSource.Token()
	if err != nil {
		log.Errorf("[resume] get access token failed:%s", err)
		return err
	}
	s := c.Session()
	payload := &dto.WSPayload{
		Data: &dto.WSResumeData{
			// 与 Identify 一致须带 "QQBot " 前缀，缺少前缀会被服务端以 4004 Authentication fail 拒绝，
			// 导致每次断线都无法续传，只能重新 Identify（丢失断线期间的事件并多耗一次建连额度）
			Token:     fmt.Sprintf("%s %s", tk.TokenType, tk.AccessToken),
			SessionID: s.ID,
			Seq:       s.LastSeq,
		},
	}
	payload.OPCode = dto.WSResume // 内嵌结构体字段，单独赋值
	return c.Write(payload)
}

// Identify 对一个连接进行鉴权，并声明监听的 shard 信息
func (c *Client) Identify() error {
	c.mu.Lock()
	// 避免传错 intent
	if c.session.Intent == 0 {
		c.session.Intent = dto.IntentGuilds
	}
	intent := c.session.Intent
	shards := c.session.Shards
	c.mu.Unlock()

	tk, err := c.session.TokenSource.Token()
	if err != nil {
		log.Errorf("[resume] get access token failed:%s", err)
		return err
	}
	payload := &dto.WSPayload{
		Data: &dto.WSIdentityData{
			Token:   fmt.Sprintf("%s %s", tk.TokenType, tk.AccessToken),
			Intents: intent,
			Shard: []uint32{
				shards.ShardID,
				shards.ShardCount,
			},
		},
	}
	payload.OPCode = dto.WSIdentity
	return c.Write(payload)
}

// Close 关闭连接（幂等，并发安全）
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		if c.conn != nil {
			if err := c.conn.Close(); err != nil {
				log.Debugf("%s, close conn err: %v", c.sessionInfo(), err)
			}
		}
		if c.heartBeatTicker != nil {
			c.heartBeatTicker.Stop()
		}
	})
}

// Session 获取client的session信息（返回拷贝，避免外部读写竞态）
func (c *Client) Session() *dto.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := *c.session
	return &cp
}

// sessionInfo 返回当前 session 字符串摘要（并发安全）
func (c *Client) sessionInfo() string {
	return c.Session().String()
}

func (c *Client) readMessageToQueue() {
	for {
		_, message, err := c.conn.ReadMessage()
		if err == nil {
			c.lastRecv.Store(time.Now().UnixNano())
		}
		if err != nil {
			log.Errorf("%s read message failed, %v, message %s", c.sessionInfo(), err, string(message))
			close(c.messageQueue)
			// accessToken过期：先清除本地缓存再拉取新 token
			if wss.IsCloseError(err, errs.WSCodeBackendAuthenticationFail) {
				token.InvalidateToken(c.session.TokenSource)
				_, _ = c.session.TokenSource.Token()
			}
			c.notifyClose(err)
			return
		}
		payload := &dto.WSPayload{}
		if err := json.Unmarshal(message, payload); err != nil {
			log.Errorf("%s json failed, %v", c.sessionInfo(), err)
			continue
		}
		payload.RawMessage = message
		payload.Session = c.Session()
		log.Infof("%s receive %s message, %s", c.sessionInfo(), dto.OPMeans(payload.OPCode), string(message))
		// 处理内置的一些事件，如果处理成功，则这个事件不再投递给业务
		if c.isHandleBuildIn(payload) {
			continue
		}
		c.messageQueue <- payload
	}
}

func (c *Client) listenMessageAndHandle() {
	defer func() {
		// panic，一般是由于业务自己实现的 handle 不完善导致
		// 打印日志后，关闭这个连接，进入重连流程
		if err := recover(); err != nil {
			websocket.PanicHandler(err, c.Session())
			c.notifyClose(fmt.Errorf("panic: %v", err))
		}
	}()
	for payload := range c.messageQueue {
		c.saveSeq(payload.Seq)
		// ready 事件需要特殊处理
		if payload.Type == "READY" {
			c.readyHandler(payload)
			continue
		}
		if payload.Type == "RESUMED" && websocket.OnResumed != nil {
			websocket.OnResumed()
		}
		// 解析具体事件，并投递给业务注册的 handler
		if err := c.handleOne(payload); err != nil {
			log.Errorf("%s parseAndHandle failed, %v", c.sessionInfo(), err)
		}
	}
	log.Infof("%s message queue is closed", c.sessionInfo())
}

// handleOne 处理一条事件；处理出错崩溃时只跳过这一条，不断开连接（goqbot 修改）
func (c *Client) handleOne(payload *dto.WSPayload) (err error) {
	defer func() {
		if r := recover(); r != nil {
			websocket.PanicHandler(r, c.Session())
			err = fmt.Errorf("处理事件 %s 时发生 panic，已跳过这条事件: %v", payload.Type, r)
		}
	}()
	return event.ParseAndHandle(payload)
}

func (c *Client) saveSeq(seq uint32) {
	if seq > 0 {
		c.mu.Lock()
		c.session.LastSeq = seq
		c.mu.Unlock()
	}
}

func (c *Client) loadSeq() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session.LastSeq
}

// isHandleBuildIn 内置的事件处理，处理那些不需要业务方处理的事件
// return true 的时候说明事件已经被处理了
func (c *Client) isHandleBuildIn(payload *dto.WSPayload) bool {
	switch payload.OPCode {
	case dto.WSHello: // 接收到 hello 后需要开始发心跳
		c.startHeartBeatTicker(payload.RawMessage)
	case dto.WSHeartbeatAck: // 心跳 ack 不需要业务处理
	case dto.WSReconnect: // 达到连接时长，需要重新连接，此时可以通过 resume 续传原连接上的事件
		c.notifyClose(errs.ErrNeedReConnect)
	case dto.WSInvalidSession: // 无效的 sessionLog，需要重新鉴权
		c.notifyClose(errs.ErrInvalidSession)
	default:
		return false
	}
	return true
}

// startHeartBeatTicker 启动定时心跳
func (c *Client) startHeartBeatTicker(message []byte) {
	helloData := &dto.WSHelloData{}
	if err := event.ParseData(message, helloData); err != nil {
		log.Errorf("%s hello data parse failed, %v, message %v", c.session, err, message)
	}
	// 根据 hello 的回包，重新设置心跳的定时器时间
	interval := time.Duration(helloData.HeartbeatInterval) * time.Millisecond
	if interval <= 0 {
		return
	}
	c.heartbeatInterval.Store(int64(interval))
	c.heartBeatTicker.Reset(interval)
}

// readyHandler 针对ready返回的处理，需要记录 sessionID 等相关信息
func (c *Client) readyHandler(payload *dto.WSPayload) {
	readyData := &dto.WSReadyData{}
	if err := event.ParseData(payload.RawMessage, readyData); err != nil {
		log.Errorf("%s parseReadyData failed, %v, message %v", c.sessionInfo(), err, payload.RawMessage)
	}
	c.version = readyData.Version
	// 基于 ready 事件，更新 session 信息
	c.mu.Lock()
	c.session.ID = readyData.SessionID
	if len(readyData.Shard) >= 2 {
		c.session.Shards.ShardID = readyData.Shard[0]
		c.session.Shards.ShardCount = readyData.Shard[1]
	}
	c.mu.Unlock()
	c.user = &dto.WSUser{
		ID:       readyData.User.ID,
		Username: readyData.User.Username,
		Bot:      readyData.User.Bot,
	}
	// 调用自定义的 ready 回调
	if event.DefaultHandlers.Ready != nil {
		event.DefaultHandlers.Ready(payload, readyData)
	}
}
