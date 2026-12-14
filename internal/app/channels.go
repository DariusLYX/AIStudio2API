package app

import (
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

func upstreamChannels(names []string) []aistudio.Channel {
	channels := make([]aistudio.Channel, 0, len(names))
	for _, name := range names {
		channels = append(channels, aistudio.Channel(name))
	}
	return channels
}

// modelChannels 解析 MODEL_CHANNELS；配置已在启动与保存时校验，此处忽略解析错误
func modelChannels(value string) map[string]aistudio.Channel {
	parsed, _ := config.ParseModelChannels(value)
	channels := make(map[string]aistudio.Channel, len(parsed))
	for model, channel := range parsed {
		channels[model] = aistudio.Channel(channel)
	}
	return channels
}

// modelAccounts 解析 MODEL_ACCOUNTS；配置已在启动与保存时校验，此处忽略解析错误
func modelAccounts(value string) map[string][]string {
	accounts, _ := config.ParseModelAccounts(value)
	return accounts
}

// accountOrder 把 ACCOUNT_ORDER 拆成依次排列的账户引用或规则名
func accountOrder(value string) []string {
	return config.ParseAccountOrderTokens(value)
}

// accountOrderRules 解析 ACCOUNT_ORDER_RULES 为多套定制账户顺序规则
func accountOrderRules(value string) []config.AccountOrderRule {
	rules, _ := config.ParseAccountOrderRules(value)
	return rules
}

// apiKeyAccounts 解析 API_KEY_ACCOUNTS；配置已在启动与保存时校验，此处忽略解析错误
func apiKeyAccounts(keys, bindings string) map[string][]string {
	accounts, _ := config.ParseAPIKeyAccounts(bindings, keys)
	return accounts
}
