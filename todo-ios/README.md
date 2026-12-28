# 待办 Todo iOS（iOS 16+，巨魔）

Todo Passcard（todo.lixining.com）原生 SwiftUI 客户端。

- 列表按 sortOrder、点圆圈完成/重开、左滑完成右滑删除、长按改优先级/紧急
- 底部快速新增（回车即加）、详细新增（备注/优先级/紧急/截止）
- 小组件「今日待办」：桌面 small/medium + 锁屏 accessory
- App Intents：快捷指令「加待办」「完成第一条待办」
- 令牌在 App 设置里填，存 Keychain；代码与仓库不含任何凭证

编译：GitHub Actions macos-15 + XcodeGen + ldid 伪签名，产出无签名 IPA，巨魔安装。
分支 todo-ios 推送即编译，产物回传 ipa-dist 分支（base64 分片）并上传 artifact。
