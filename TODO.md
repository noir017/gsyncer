# TODO

- [ ] 修复 rsync 统计解析遇千位逗号截断数值的问题：修改 `internal/syncer/helpers.go` 的 `parseStats`/`lastInt`，兼容带逗号的字节数与文件数并补回归测试，解决日志与通知钩子中传输量失真（出处：`internal/syncer/helpers.go:27-60`、`helpers_test.go:18`）
- [ ] 清理测试文件中的非中性主机名与样例路径，统一替换为通用占位符（出处：`internal/tui/form_schedule_test.go:42,51`、`internal/notify/notify_test.go:65,68,96`、`status_test.go:74,80-81`、`internal/syncer/warning_test.go:91,94`）
- [ ] 对齐或标注归档 `docs/gsyncer.md`：更新与当前版本脱节的模块、CLI 与预检描述，避免与 `README.md` 冲突（出处：`docs/gsyncer.md:1-89`）
- [ ] 删除已合并的远端旧分支 `origin/feat/archive-mode-and-ci`（出处：`git branch -a`，已合并于 `d5c299f`）
- [ ] 为 `summary.log` 增加体积/行数轮转并在汇总中展示最慢条目耗时（待定）：避免长期无限增长并便于排查单次慢同步（出处：`internal/logx/logx.go:131-150`）
