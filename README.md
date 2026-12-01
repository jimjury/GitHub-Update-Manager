# GitHub Update Manager · v1.0.0

Windows 10/11 x64 便携式多项目更新管理器。Go 单文件 EXE，双击后在默认浏览器打开只监听 127.0.0.1 的中文管理界面。无需安装 Python、Go 或 Git（开发构建需要 Go 1.23+）。

## 使用
1. 下载 Releases 中的 `GitHub-Update-Manager.exe`，放在独立目录。双击。
2. 添加 GitHub 仓库及独立本地部署目录（输入完整绝对路径）。不要选择系统目录、Git 工作区或整个磁盘。
3. 选择分支源码 ZIP，或者 Release 中准确的 `.zip` / `.exe` 附件名。自动模式只在没有指定附件时回退到默认分支；不会拿源码替换 EXE。
4. 检测后，如果确认本地文件等于远程版本，点击登记本地版本，否则点击更新所选。关闭目标程序再更新。
5. 可对每个项目启用定时检测（至少 15 分钟）；定时任务仅检测。关闭浏览器不会退出后台，左侧退出按钮才停止程序。
6. 连接设置支持当前会话的只读 GitHub Token（不持久化）。公开仓库可免 Token；私有仓库仅支持授权检测，下载未实现。
7. 更新在同磁盘临时目录下载、校验、解压并准备新目录，保留原目录作为 `.gum-backup-*`。采用覆盖式部署，远程删除的旧文件不会自动删除；同名配置可能被覆盖，旧配置在备份中。备份不会自动清理。回滚使用上次备份，当前目录另存。更新完成不代表目标应用已通过运行验证。
8. 软件自身更新使用固定仓库 `jimjury/GitHub-Update-Manager` 最新正式 Release、精确附件名和 GitHub SHA-256 digest；仅接受更高的三段数字版本。PowerShell 等待主程序退出后备份并替换 EXE，再启动。若替换失败尝试恢复。Windows 上实际自更新流程仍需验收。

## 构建与发布
```powershell
go test ./...
$env:GOOS='windows'; $env:GOARCH='amd64'; $env:CGO_ENABLED='0'
go build -trimpath -ldflags '-s -w -H=windowsgui' -o GitHub-Update-Manager.exe .
```
GitHub Actions 工作流会在 main 推送和手动触发时测试、构建，并在对应版本尚无 Release 时创建 Release。先修改 `main.go` 的 `version` 再发布新版本。需允许 Actions 及仓库内容写入。若工作流未提交，可手工创建 Release，标签 `v1.0.0` 并上传同名 EXE。

## 安全及限制
- 仅更新可信仓库；普通更新在 GitHub 提供 digest 时校验 SHA-256，自身更新强制要求 digest。未签名 EXE 可能触发 Windows SmartScreen。
- GitHub 403/429：提示认证/限流并根据响应头暂停请求；404：明确区分仓库检测失败与无 Release 的源码回退；不会绕过访问权限。网络、权限或 GitHub 服务故障仍可能导致失败。
- 本地状态保存在 `%APPDATA%\GitHub-Update-Manager\state.json`。目前请勿同时打开多个实例；无开机自启、托盘、自动安装、Git 原生 pull、私有附件下载或正式代码签名。
- 单次下载最大 2 GiB，解压上限 4 GiB。更新需足够磁盘空间存放原目录、下载包和临时目录。
- 当前已在 Linux 运行模拟测试，并交叉编译 Windows x64 EXE；真实 Windows 运行、联网、文件占用和自更新仍需实机验证。
