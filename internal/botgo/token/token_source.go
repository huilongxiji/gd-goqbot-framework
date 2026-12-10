// Package token 基于 golang.org/x/oauth2 标准实现 token source，
// 负责获取与定时刷新 QQ 机器人的 access_token。
package token

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"
	"goqbot/internal/botgo/constant"
	"goqbot/internal/botgo/errs"
	"goqbot/internal/botgo/log"
)

const (
	// TypeBearer ..
	TypeBearer string = "Bearer"
	// TypeQQBot ..
	TypeQQBot string = "QQBot"

	defaultExpiryDeltaMillSec  = 9000 // 与oauth2.defaultExpiryDelta - time.Second
	randTimeUpperLimitMilliSec = 500  // 随机时间区间Sec
)

type qqBotTokenReq struct {
	AppID        string `json:"appId"`
	ClientSecret string `json:"clientSecret"`
}

type qqBotTokenRsp struct {
	Code        int    `json:"code"`
	Message     string `json:"message"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

func (r *qqBotTokenRsp) UnmarshalJSON(data []byte) error {
	// 创建一个临时结构体来解析 JSON 数据
	// expires_in：旧接口下发字符串 "7200"，新版文档标注为 number，两种都兼容
	var temp struct {
		Code        int             `json:"code"`
		Message     string          `json:"message"`
		AccessToken string          `json:"access_token"`
		ExpiresIn   json.RawMessage `json:"expires_in"`
	}

	// 解析 JSON 数据到临时结构体
	if err := json.Unmarshal(data, &temp); err != nil {
		return err
	}

	var expiresIn int64
	if raw := strings.Trim(strings.TrimSpace(string(temp.ExpiresIn)), `"`); raw != "" && raw != "null" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return err
		}
		expiresIn = v
	}

	// 赋值给结构体字段
	r.ExpiresIn = expiresIn
	r.Code = temp.Code
	r.Message = temp.Message
	r.AccessToken = temp.AccessToken
	return nil
}

// QQBotCredentials QQ机器人appid、secret
type QQBotCredentials struct {
	AppID     string `yaml:"appid"`
	AppSecret string `yaml:"secret"`
}

// QQBotTokenSource QQ机器人token source
type QQBotTokenSource struct {
	credentials *QQBotCredentials
	cachedToken atomic.Pointer[oauth2.Token]
	sg          singleflight.Group
}

// NewQQBotTokenSource 初始化
func NewQQBotTokenSource(credentials *QQBotCredentials) oauth2.TokenSource {
	return &QQBotTokenSource{
		credentials: credentials,
	}
}

// InvalidateToken 使当前缓存的 token 立即失效（如收到 WS 4004 鉴权失败时强制下次 Token() 重新拉取）
func InvalidateToken(ts oauth2.TokenSource) {
	if q, ok := ts.(*QQBotTokenSource); ok && q != nil {
		q.cachedToken.Store(nil)
	}
}

// Token 获取access token
func (w *QQBotTokenSource) Token() (*oauth2.Token, error) {
	if token := w.cachedToken.Load(); token != nil && token.Valid() {
		return token, nil
	}
	// 获取新的access rawToken
	newToken, err, shard := w.sg.Do("retrieve access rawToken", func() (interface{}, error) {
		if token := w.cachedToken.Load(); token != nil && token.Valid() {
			return token, nil
		}
		return w.getNewToken()
	})
	log.Debugf("shared flight:%v", shard)
	if err != nil {
		return nil, err
	}
	tk := newToken.(*oauth2.Token)
	w.cachedToken.Store(tk)
	return tk, nil
}

func (w *QQBotTokenSource) getNewToken() (*oauth2.Token, error) {
	retrieveReq := qqBotTokenReq{
		AppID:        w.credentials.AppID,
		ClientSecret: w.credentials.AppSecret,
	}
	data, err := json.Marshal(retrieveReq)
	if err != nil {
		return nil, err
	}
	payload := bytes.NewReader(data)
	// 请求体含 clientSecret，日志只记录 appId
	log.Debugf("retrieve access token URL:%v appId:%v", getTokenURL(), w.credentials.AppID)
	req, err := http.NewRequest(http.MethodPost, getTokenURL(), payload)
	if err != nil {
		log.Errorf("init http req failed:%v", err)
		return nil, err
	}
	req.Header.Add("Content-Type", "application/json")
	client := &http.Client{
		Timeout: 10 * time.Second,
	}
	rsp, err := client.Do(req)
	if err != nil {
		log.Errorf("retrieve token failed:%v", err)
		return nil, err
	}
	defer func() {
		_ = rsp.Body.Close()
	}()
	rspTraceID := rsp.Header.Get(constant.HeaderTraceID)
	body, err := io.ReadAll(rsp.Body)
	if err != nil {
		log.Errorf("read rsp failed:%v", err)
		return nil, err
	}
	// 响应体含 access_token，不写入日志
	log.Debugf("retrieve access token rsp size:%d traceID:%v", len(body), rspTraceID)
	retrieveRsp := &qqBotTokenRsp{}
	if err = json.Unmarshal(body, retrieveRsp); err != nil {
		log.Errorf("unmarshal rsp failed:%v traceID:%v", err, rspTraceID)
		return nil, err
	}
	if retrieveRsp.Code != 0 {
		log.Errorf("query acessToken err:%v.%v traceID:%v", retrieveRsp.Code, retrieveRsp.Message, rspTraceID)
		return nil, fmt.Errorf("%v.%v", retrieveRsp.Code, retrieveRsp.Message)
	}
	expiry := time.Now().Add(time.Duration(retrieveRsp.ExpiresIn) * time.Second)
	return &oauth2.Token{
		AccessToken: retrieveRsp.AccessToken,
		TokenType:   TypeQQBot,
		Expiry:      expiry,
		ExpiresIn:   retrieveRsp.ExpiresIn,
	}, nil
}

// GetAppID 获取appid
func (w *QQBotTokenSource) GetAppID() string {
	if w == nil || w.credentials == nil {
		return ""
	}
	return w.credentials.AppID
}

// StartRefreshAccessToken 启动获取AccessToken的后台刷新。
// onFatal 在命中致命错误（如 IP 白名单拒绝 11298）时回调；回调后本协程继续循环，
// 是否真正停止由调用方通过 cancel(ctx) 决定（stop/exit），retry 策略下不取消以便自动恢复。
func StartRefreshAccessToken(ctx context.Context, tokenSource oauth2.TokenSource, onFatal func(error)) error {
	tk, err := tokenSource.Token()
	if err != nil {
		return err
	}
	log.Debugf("token type:%v expiry:%v", tk.TokenType, tk.Expiry)
	go func() {
		var consecutiveFailures int
		for {
			var refreshMilliSec int64
			// 上一轮获取 tk 失败：退避重试，不再 panic
			if tk == nil {
				consecutiveFailures++
				// 指数退避：1s、2s、4s…上限 60s
				backoff := int64(1000) << (consecutiveFailures - 1)
				if backoff > 60000 {
					backoff = 60000
				}
				refreshMilliSec = backoff
			} else {
				consecutiveFailures = 0
				refreshMilliSec = getRefreshMilliSec(tk.ExpiresIn)
			}
			log.Debugf("refresh after %d milli sec", refreshMilliSec)
			timer := time.NewTimer(time.Duration(refreshMilliSec) * time.Millisecond)
			select {
			case <-timer.C:
				{
					log.Debugf("start to refresh access token %s", time.Now().Format(time.StampMilli))
					tk, err = tokenSource.Token()
					if err != nil {
						log.Errorf("refresh access token failed:%s", err)
						tk = nil
						if errs.IsIPWhitelistRejected(err) && onFatal != nil {
							onFatal(err)
						}
					}
					timer.Stop()
				}
			case <-ctx.Done():
				{
					log.Warnf("recv ctx:%v exit refresh token", ctx.Err())
					timer.Stop()
					return
				}
			}
		}
	}()
	return nil
}

// getRefreshSec 为token刷新保留提前量。避免由于网络延迟等原因导致的token刷新不及时。
func getRefreshMilliSec(tokenTTLSec int64) int64 {
	refreshMilliSec := tokenTTLSec * 1000
	if refreshMilliSec < defaultExpiryDeltaMillSec {
		return refreshMilliSec
	}
	refreshMilliSec -= defaultExpiryDeltaMillSec
	// 随机化，避免所有机器人都同时获取access_token
	if refreshMilliSec > randTimeUpperLimitMilliSec {
		jitter := rand.Int63n(randTimeUpperLimitMilliSec)
		log.Debugf("rand:%d", jitter)
		refreshMilliSec -= jitter
	}
	return refreshMilliSec
}

func getTokenURL() string {
	return fmt.Sprintf("%v%v", constant.TokenDomain, "/app/getAppAccessToken")
}
