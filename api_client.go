package main

import "context"

// CallAPI 保留旧 API 入口，并在每次调用时读取 provider 环境配置。
func CallAPI(
	ctx context.Context,
	messages []map[string]any,
	systemPrompt string,
	toolsSchema []map[string]any,
) (map[string]any, error) {
	provider, err := MakeDefaultProvider()
	if err != nil {
		return nil, err
	}
	return provider.Complete(ctx, messages, systemPrompt, toolsSchema, nil)
}
