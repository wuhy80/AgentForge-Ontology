---
id: mcp
title: 连接智能体客户端
summary: 用独立外部凭据或受支持OAuth连接MCP，并验证撤权。
category: 管理与接入
related: permissions,query,automation
---
## 创建有范围的连接 {#connect}

在“设置”打开“第三方 Key”，填写能说明用途的“Key 名称”，选择必要的权限范围和有效期，点击“生成 Key”。复制本次显示的Key到客户端独立凭据存储，不把它写入模型提示词或仓库。当前用户的业务权限仍决定能看到和调用什么。

客户端使用部署提供的MCP地址（服务路径为/mcp），选择Streamable HTTP。外部访问要求HTTPS，按客户端能力在Authorization请求头使用Bearer凭据。支持OAuth的客户端可使用相应授权流程；客户端支持MCP不等于支持浏览器OAuth。

## 核对发现、查询和调用 {#verify}

1. 连接后先读取当前上下文和可用分类。
2. 发现模型并读取最小语义说明，使用稳定ID进行有界查询。
3. 选择已生效的纯计算 Action，核对签名。调用 `invoke_action` 时提供 `definitionId`、`input` 和 `idempotencyKey`。同一次调用重试时保留原参数和原键。通过 `get_invocation` 查询原调用结果。MCP 不接受草稿或有副作用的调用。
4. 在工作台撤销这条连接，核对客户端后续请求被拒绝。

![智能体通过公开MCP进入模型、数据与受控调用的流程](images/mcp-flow.svg)

## 连接失败时 {#errors}

检查地址、HTTPS、客户端协议、凭据有效期、连接scope和本人当前业务权限。不要把工作台Cookie复制成长期凭据，也不要通过改写Origin、内部服务身份或私有数据库连接规避授权。

真实客户端及版本支持范围以部署和联调记录为准；发现到定义不保证其查询布局或执行组合已经支持。需要帮助时提供客户端版本、操作名称和安全错误码，移除凭据及业务内容。
