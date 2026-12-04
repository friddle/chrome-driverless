package main

import "context"

// stdinCtx CLI 通道单次执行上下文（进程即一次调用，超时由连接器 config.timeoutSec 约束）。
func stdinCtx() context.Context { return context.Background() }
