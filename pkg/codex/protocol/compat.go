package protocol

import "encoding/json"

// DatumElement 兼容新增 Skill roots 前生成器公开的模型目录类型名称。
type DatumElement = ModelListResponseDatum

// ErrorClass 兼容新增 Skill roots 前生成器公开的 Thread Item 错误类型名称。
type ErrorClass = ItemError

// System 兼容新增 Skill scope 后生成器公开的配置层 system 枚举名称。
const System = ConfigLayerSourceTypeSystem

// UnmarshalJSON 兼容返回数值余额的旧服务端，保留十进制精度和字符串原文。
func (c *CreditsClass) UnmarshalJSON(data []byte) error {
	type credits CreditsClass
	var wire struct {
		// credits 复用生成字段，避免递归调用本方法。
		credits
		// Balance 只对余额兼容 number 和 string 两种表示。
		Balance json.RawMessage `json:"balance"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if raw := wire.Balance; len(raw) != 0 && string(raw) != "null" {
		var balance string
		if raw[0] == '"' {
			if err := json.Unmarshal(raw, &balance); err != nil {
				return err
			}
		} else {
			var n json.Number
			if err := json.Unmarshal(raw, &n); err != nil {
				return err
			}
			balance = n.String()
		}
		wire.credits.Balance = &balance
	}
	*c = CreditsClass(wire.credits)
	return nil
}

// UnmarshalJSON 兼容旧版 skills/list 省略 enabled 的条目，只有显式禁用才隐藏。
func (s *SkillElement) UnmarshalJSON(data []byte) error {
	type skill SkillElement
	entry := skill{Enabled: true}
	if err := json.Unmarshal(data, &entry); err != nil {
		return err
	}
	*s = SkillElement(entry)
	return nil
}
