package v1

import (
	"context"
	"errors"
	"fmt"

	"goqbot/internal/botgo/dto"
	"goqbot/internal/botgo/log"
)

// WS 获取 WSS 接入点。
// 优先请求 /gateway/bot（带建议分片数和建连频控）；官方新版文档只列出 /gateway（只返回 url），
// 所以 /gateway/bot 失败时自动改用 /gateway：分片数和并发都按 1 处理，频控信息为空，Fallback=true。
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
		err = errors.New("没有返回 url")
	}
	log.Warnf("[ws] 获取 /gateway/bot 失败（%v），改用 /gateway", err)

	resp2, err2 := o.request(ctx).
		SetResult(dto.WebsocketAP{}).
		Get(o.getURL(gatewayURI))
	if err2 != nil {
		return nil, fmt.Errorf("获取 WS 接入点失败：/gateway/bot：%v；/gateway：%w", err, err2)
	}
	ap := resp2.Result().(*dto.WebsocketAP)
	if ap.URL == "" {
		return nil, fmt.Errorf("获取 WS 接入点失败：/gateway/bot：%v；/gateway 没有返回 url", err)
	}
	ap.Shards = 1
	ap.SessionStartLimit = dto.SessionStartLimit{MaxConcurrency: 1}
	ap.Fallback = true
	return ap, nil
}
