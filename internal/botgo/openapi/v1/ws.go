package v1

import (
	"context"
	"errors"
	"net/http"

	"goqbot/internal/botgo/dto"
	"goqbot/internal/botgo/errs"
	"goqbot/internal/botgo/log"
)

// WS 获取 WSS 接入点。
// 优先请求 /gateway/bot（带建议分片数和建连频控）；官方新版文档只列出 /gateway（只返回 url），
// 所以 /gateway/bot 接口本身不可用时（HTTP 4xx/5xx、没返回 url）改用 /gateway：分片数和并发都按 1 处理，
// 频控信息为空，Fallback=true。鉴权失败、IP 白名单被拒、网络不通、ctx 取消时 /gateway 同样会失败，直接返回原错误。
func (o *openAPI) WS(ctx context.Context, _ map[string]string, _ string) (*dto.WebsocketAP, error) {
	resp, err := o.request(ctx).
		SetResult(dto.WebsocketAP{}).
		Get(o.getURL(gatewayBotURI))
	if err == nil {
		ap := resp.Result().(*dto.WebsocketAP)
		if ap.URL != "" {
			if ap.Shards == 0 {
				ap.Shards = 1
			}
			return ap, nil
		}
		err = errs.New(errs.CodeURLInvalid, "/gateway/bot 没有返回接入点地址")
	}
	if !gatewayFallbackAllowed(ctx, err) {
		return nil, err
	}
	log.Warnf("[ws] 获取 /gateway/bot 失败，改用 /gateway: %v", err)

	resp, err2 := o.request(ctx).
		SetResult(dto.WebsocketAP{}).
		Get(o.getURL(gatewayURI))
	if err2 != nil {
		log.Errorf("[ws] /gateway 也获取失败: %v", err2)
		return nil, err2
	}
	ap := resp.Result().(*dto.WebsocketAP)
	if ap.URL == "" {
		return nil, errs.New(errs.CodeURLInvalid, "/gateway 没有返回接入点地址")
	}
	ap.Shards = 1
	ap.SessionStartLimit = dto.SessionStartLimit{MaxConcurrency: 1}
	ap.Fallback = true
	return ap, nil
}

// gatewayFallbackAllowed 判断 /gateway/bot 的失败是否值得改用 /gateway：
// 只有接口本身返回了 HTTP 错误或没返回 url 才改用；鉴权失败（401/403、11244）、IP 白名单被拒（11298）、
// ctx 取消和网络错误（不是 *errs.Err）换成 /gateway 也一样失败，直接返回原错误。
func gatewayFallbackAllowed(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errs.IsIPWhitelistRejected(err) || errs.IsTokenExpired(err) {
		return false
	}
	var e *errs.Err
	if !errors.As(err, &e) {
		return false
	}
	switch e.Code() {
	case http.StatusUnauthorized, http.StatusForbidden:
		return false
	}
	return true
}
