package dto

// C2CFriendData c2c 好友事件信息（FRIEND_ADD / FRIEND_DEL）
type C2CFriendData struct {
	OpenID     string        `json:"openid"`
	Timestamp  FlexInt64     `json:"timestamp"`             // 添加/删除机器人好友时间戳（兼容字符串和数字）
	Scene      FlexInt64     `json:"scene,omitempty"`       // 添加来源场景值（FRIEND_ADD）
	SceneParam string        `json:"scene_param,omitempty"` // 场景参数（FRIEND_ADD）
	ShortCode  string        `json:"short_code,omitempty"`  // 机器人分享链接的短链 code（FRIEND_ADD）
	Author     *FriendAuthor `json:"author,omitempty"`      // 用户信息（跨应用 union_openid）
	Nick       string        `json:"nick"`                  // 待事件链路补充
	Avatar     string        `json:"avatar"`                // 待事件链路补充
	EventID    string        `json:"-"`                     // 外层 payload 的 id，被动回复用 event_id（事件分发时注入）
}

// FriendAuthor 好友事件里的用户信息
type FriendAuthor struct {
	UnionOpenID string `json:"union_openid"` // 用户跨应用统一 OpenID
}

// UnionOpenIDOf 取好友事件的跨应用 union_openid（没有则为空）
func (d *C2CFriendData) UnionOpenIDOf() string {
	if d == nil || d.Author == nil {
		return ""
	}
	return d.Author.UnionOpenID
}
