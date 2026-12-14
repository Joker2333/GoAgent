# SQLite诊断档案

只复制顶层诊断材料；原标准库overlay源码追加.txt，防止go test ./...误把它当作本SDK测试包。完整修复前SDK源码另在Demo证据的sdk-v07-first-tested-source.tar.gz，新增回归与精确差异在本目录patch。overlay.json和诊断脚本保留原执行绝对路径，复跑需在新临时副本中按本机路径调整，勿直接修补当前SDK。

重命名：{"stdlib-sql-overlay.go": "stdlib-sql-overlay.go.txt"}
