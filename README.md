# MPing

PC 后台服务：每天生成一份 20 首的推荐歌单，手机在局域网内播放。设计与接口见 [框架.md](框架.md)。

Go 源码在 `scripts/`，端到端冒烟脚本为 `e2e_check.py`。

构建与验证（Windows）：

    build.bat          # 编译到 bin/mping.exe
    go test ./...      # 运行全部测试

运行 `bin\mping.exe` 后从托盘打开管理页选择曲库；手机访问管理页显示的地址即可。
