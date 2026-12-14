package config

import (
	"fmt"
	"path"
	"strings"
	"unicode"
)

// AccountOrderRuleKind 表示一条定制账户顺序规则的匹配类型
type AccountOrderRuleKind string

const (
	// OrderRuleNamed 表示命名顺序预设（可供 ACCOUNT_ORDER / X-AIStudio-Account-Order 引用，也匹配同名模型或别名）
	OrderRuleNamed AccountOrderRuleKind = "named"
	// OrderRuleModel 表示 model=<模型ID或通配符> 规则
	OrderRuleModel AccountOrderRuleKind = "model"
	// OrderRuleAPIKey 表示 key=<API key> 规则
	OrderRuleAPIKey AccountOrderRuleKind = "key"
)

// AccountOrderRule 表示一条定制的账户按序耗尽规则
type AccountOrderRule struct {
	Kind     AccountOrderRuleKind
	Target   string
	Accounts []string
}

// ParseAccountOrderTokens 将 ACCOUNT_ORDER 或请求头中的顺序表达式拆分为账户引用 token（支持 , | > / 或空白分隔）
func ParseAccountOrderTokens(value string) []string {
	var tokens []string
	for _, token := range strings.FieldsFunc(value, func(char rune) bool {
		return char == ',' || char == '|' || char == '>' || char == '/' || unicode.IsSpace(char)
	}) {
		if token = strings.TrimSpace(token); token != "" {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

// ParseAccountOrderRules 解析逗号或分号分隔的定制顺序规则（<规则名|model=模型|key=密钥>:<账户1>|<账户2> 或 <账户1>><账户2>）
func ParseAccountOrderRules(value string) ([]AccountOrderRule, error) {
	var rules []AccountOrderRule
	seen := make(map[string]struct{})
	for _, raw := range strings.FieldsFunc(value, func(char rune) bool { return char == ',' || char == ';' || char == '\n' || char == '\r' }) {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		selector := strings.TrimSpace(item[:max(index, 0)])
		var accounts []string
		if index >= 0 {
			for _, token := range strings.FieldsFunc(item[index+1:], func(char rune) bool {
				return char == '|' || char == '>' || char == '/' || unicode.IsSpace(char)
			}) {
				if token = strings.TrimSpace(token); token != "" {
					accounts = append(accounts, token)
				}
			}
		}
		prefix, rest, hasEq := strings.Cut(selector, "=")
		lowerPrefix := strings.ToLower(strings.TrimSpace(prefix))
		isKeyRule := hasEq && lowerPrefix == "key"
		isModelRule := hasEq && lowerPrefix == "model"
		if index < 0 || selector == "" || len(accounts) == 0 {
			if isKeyRule {
				return nil, fmt.Errorf("ACCOUNT_ORDER_RULES 的 key 规则写成 key=API key:账户>账户")
			}
			return nil, fmt.Errorf("ACCOUNT_ORDER_RULES 的每一项写成 规则名:账户>账户（或 model=模型:账户|账户）")
		}
		var rule AccountOrderRule
		var dedupKey string
		switch {
		case isKeyRule:
			target := strings.TrimSpace(rest)
			if target == "" {
				return nil, fmt.Errorf("ACCOUNT_ORDER_RULES 的 key 规则缺少 API key")
			}
			rule = AccountOrderRule{Kind: OrderRuleAPIKey, Target: target, Accounts: accounts}
			dedupKey = string(rule.Kind) + "\x00" + rule.Target
		case isModelRule:
			target := strings.TrimPrefix(strings.TrimSpace(rest), "models/")
			if target == "" {
				return nil, fmt.Errorf("ACCOUNT_ORDER_RULES 的 model 规则缺少模型名")
			}
			if _, err := path.Match(strings.ToLower(target), ""); err != nil {
				return nil, fmt.Errorf("ACCOUNT_ORDER_RULES 中模型通配符 %q 无效", target)
			}
			rule = AccountOrderRule{Kind: OrderRuleModel, Target: target, Accounts: accounts}
			dedupKey = string(rule.Kind) + "\x00" + strings.ToLower(rule.Target)
		default:
			target := strings.TrimPrefix(strings.TrimSpace(selector), "@")
			if target == "" {
				return nil, fmt.Errorf("ACCOUNT_ORDER_RULES 规则名不能为空")
			}
			rule = AccountOrderRule{Kind: OrderRuleNamed, Target: target, Accounts: accounts}
			dedupKey = string(rule.Kind) + "\x00" + strings.ToLower(rule.Target)
		}
		if _, exists := seen[dedupKey]; exists {
			if rule.Kind == OrderRuleAPIKey {
				return nil, fmt.Errorf("ACCOUNT_ORDER_RULES 中同一 key 重复")
			}
			return nil, fmt.Errorf("ACCOUNT_ORDER_RULES 中规则 %s 重复", rule.Target)
		}
		seen[dedupKey] = struct{}{}
		rules = append(rules, rule)
	}
	return rules, nil
}
