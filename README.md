# 鲸门 Whalegate

本机多平台大模型网关：一个本地地址，多个上游平台，各用各的凭据。

- 源码与文档：[`tool/whalegate`](tool/whalegate/README.md)
- 配置模板：[`tool/whalegate/config.example.yaml`](tool/whalegate/config.example.yaml)
- 安全策略：[`SECURITY.md`](SECURITY.md)

```bash
cd tool/whalegate
go build ./...
go run ./cmd/gateway -headless -config config.yaml
# 控制台：http://127.0.0.1:8787/
```

功能、平台类型、客户端接入方式、WorkBuddy/网页会话说明和已知限制都在
[`tool/whalegate/README.md`](tool/whalegate/README.md)。

## 仓库结构

```
.
├── tool/whalegate/     Go 模块：网关、控制台、上游适配器
├── .github/workflows/  CI（Windows + Linux）
└── SECURITY.md
```

## 许可

本项目采用 [MIT 许可证](LICENSE)。
