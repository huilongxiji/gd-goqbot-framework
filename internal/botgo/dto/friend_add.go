package dto

// C2CFriendData c2c 好友事件信息（FRIEND_ADD / FRIEND_DEL）
type C2CFriendData struct {
	OpenID     string    `json:"openid"`
	Timestamp  int       `json:"timestamp"`             // 添加/删除机器人好友时间戳
	Scene      FlexInt64 `json:"scene,omitempty"`       // 添加来源场景值（FRIEND_ADD）
	SceneParam string    `json:"scene_param,omitempty"` // 场景参数（FRIEND_ADD）
	Nick       string    `json:"nick"`                  // 待事件链路补充
	Avatar     string    `json:"avatar"`                // 待事件链路补充
	EventID    string    `json:"-"`                     // 外层 payload 的 id，被动回复用 event_id（事件分发时注入）
}
