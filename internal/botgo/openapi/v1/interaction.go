package v1

import (
	"context"
)

// HeaderCallbackAppID 互动按钮第三方回调 appID
const HeaderCallbackAppID = "X-Callback-AppID"

// PutInteraction 更新 interaction（互动回执）。
// body 是 JSON 字符串，resty 对字符串 body 默认发 text/plain，所以显式声明 application/json。
func (o *openAPI) PutInteraction(ctx context.Context,
	interactionID string, body string) error {
	_, err := o.request(ctx).
		SetHeader(HeaderCallbackAppID, o.GetAppID()).
		SetHeader("Content-Type", "application/json").
		SetPathParam("interaction_id", interactionID).
		SetBody(body).
		Put(o.getURL(interactionsURI))
	return err
}
