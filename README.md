<div align="center">

# BinancePayTool

**基于官方只读 API 的币安支付（Binance Pay）个人收款网关**

*单二进制 · 零手续费 · 即时到账 · USDT / USDC 1:1 自动互通核销*

[![CI](https://github.com/qianyubtc/BinancePayTool/actions/workflows/ci.yml/badge.svg)](https://github.com/qianyubtc/BinancePayTool/actions)
[![Go Version](https://img.shields.io/badge/Go-1.25+-00ADD8?logo=go&logoColor=white)](server/go.mod)
[![Docker](https://img.shields.io/badge/Docker-Ready-2496ED?logo=docker&logoColor=white)](Dockerfile)
[![SDKs](https://img.shields.io/badge/SDK-Go%20%7C%20Python%20%7C%20PHP%20%7C%20Java-F0B90B)](sdk/)
[![License: MIT](https://img.shields.io/badge/License-MIT-22C55E.svg)](LICENSE)

[核心原理](#核心原理) · [核心特性](#核心特性) · [快速开始](#快速开始) · [多语言 SDK](#多语言-sdk-与接入流程) · [配置参考](#配置参考) · [风险与边界](#风险与边界)

</div>

> [!NOTE]
> **独立社区项目声明**：本项目为社区开源项目，与 Binance 无任何官方关联、背书或合作。仓库名中的 “Binance” 仅用于说明所对接的支付渠道。

---

## 为什么做 BinancePayTool？

币安官方 Binance Pay 商户 API 仅面向**企业实体账户**开放（个人商户账户已于 2025-02-28 终止）。对于个人开发者与独立创作者，过去往往只能面临艰难取舍：

| 方案 | 手续费与到账 | 稳定性与合规 | 自动化程度 |
| --- | --- | --- | --- |
| 链上收款（TRC20 / BEP20 等） | 需链上 Gas 与区块确认等待 | 不依赖币安账号 | 自动 |
| 逆向私有接口 / 模拟登录 | 0 手续费 | 极易失效且高风控 | 脆弱 |
| 人工截图对账 | 0 手续费 | 稳定但人力成本高 | 全手动 |
| **BinancePayTool** | **0 手续费 · 秒级到账** | **仅调官方公开只读 API** | **全自动核销 + 签名回调** |

BinancePayTool 仅调用币安官方公开的**只读流水接口** `GET /sapi/v1/pay/transactions` 轮询收款记录，不依赖企业资质、不接触资金划转权限，将普通币安个人账户升级为可回调业务系统的标准化收款网关。

---

## 核心原理

### 交易闭环时序

```mermaid
sequenceDiagram
    autonumber
    participant U as 付款方（币安 App）
    participant S as 业务系统
    participant G as BinancePayTool
    participant B as 币安官方 API（只读）

    S->>G: 创建订单（HMAC-SHA256 签名，如 10 USDT）
    G-->>S: 返回唯一金额 10.0037 + 收银页 pay_url + 备注码
    S->>U: 展示自建收银台或跳转托管收银页
    U->>U: 币安 App 转入 10.0037（USDT 或 USDC，0 手续费即时到账）
    loop 每 POLL_INTERVAL 秒（有待核销订单时触发）
        G->>B: GET /sapi/v1/pay/transactions
        B-->>G: 最新入账流水（金额 / 币种 / 备注 / orderId / 付款方）
    end
    G->>G: 三重规则核销（USDT/USDC 1:1 自动匹配）→ 订单置为 paid
    G->>S: 推送签名 Webhook（失败按 0s→3h 7 次梯度重试）
    G-->>U: 收银页实时确认 → 跳转 return_url
```

### 三重自动核销机制

关键接口行为均经真实账号实测验证：币安 Pay 支持至少 4 位小数、转账备注原样回传、App 账单订单编号与接口 `orderId` 一致、到账后数秒内流水可见。

| 优先级 | 核销方式 | 触发逻辑 | 适用场景 |
| :---: | --- | --- | --- |
| **①** | **唯一金额匹配** | 为每笔订单分配唯一小数尾数（如 `10` → `10.0037`），付款金额即订单指纹 | 绝大多数付款场景，无需填写备注 |
| **②** | **备注码兜底** | 订单附带 6 位唯一备注码，转账备注命中且实付 ≥ 基础金额即可核销 | 付款方手动抹掉小数尾数但填写了备注 |
| **③** | **回填订单编号** | 付款方在收银页回填币安 18 位订单编号触发即时拉单核验（受时间窗与绑定校验保护） | 过期宽限后补单 / 主动加速确认 |

> [!TIP]
> **USDT / USDC 1:1 美元稳定币自动互通核销**：当 `CURRENCIES` 同时包含 `USDT,USDC`（默认配置）时，无论付款方在币安 App 中实际选择转出 **USDT** 还是 **USDC**，只要满足金额或备注规则即自动 1:1 核销成功；订单与 Webhook 回调中的 `currency` 字段会如实记录实际到账币种，且唯一尾数分配与 24h 冷却期跨 USDT / USDC 联合防撞，非美元稳定币（如 `BNB`）仍严格按 `CURRENCY` 拦截。

---

## 核心特性

### 极简运维与零外部依赖
- **单二进制 + SQLite（WAL）**：无 Redis、无 MySQL 依赖，单机内存占用极低，支持 Docker 一键构建与运行。
- **内置可观测性**：提供 `/healthz` 健康探针与运维告警 Webhook（`ALERT_WEBHOOK_URL`），自动上报连续拉单失败与回调队列积压异常。
- **按需拉取省权重**：无待核销订单时不轮询币安接口，避免无谓消耗 API 权重。

### 高可靠资金核销与并发控制
- **递进式尾数分配**：优先分配 `0.0001–0.0099` 档（付款方最多多付不到一分钱），用满自动递增到三位/四位档，单价位最高支持 9,999 笔并发。
- **24 小时尾数冷却**：订单成交、过期或关闭后，对应尾数金额默认冷却 24h 不复用，杜绝迟付错配。
- **严谨的状态与防毒化保护**：一笔币安流水按 `binance_order_id` 全局幂等消费；少付流水不会把订单锁死在终态；过期后宽限期（默认 30 分钟）内到账仍可自动确认。

### 开箱即用的收银台与多账号能力
- **全端自适应托管收银页**：按设备自动切换 **桌面端二维码 / 手机端一键唤起币安 App / 手动按 UID 转账**，内置大字尾数高亮、一键复制、倒计时、3 秒轮询、回填核验与深色模式。
- **动态多收款账号隔离**：支持通过 API 动态增删收款账号（各自独立只读 API Key），下单指定 `account_id` 即可独立轮询、独立防撞、独立展示收款信息（详见 [接入协议 §2.6](docs/protocol.md)）。
- **内置 `/demo` 体验站**：默认关闭，按需开启即可对外展示限额与限流受控的在线收银体验。

### 生产级安全设计
- **最小权限原则**：币安 API Key **仅需「允许读取」权限**，强烈建议绑定服务器 IP 白名单；网关永不持有、永不调用任何提现或转账接口。
- **动态账号密钥静态加密**：入库的多账号 API Secret 使用 `AES-GCM` 加密落盘。
- **双向防重放签名**：商户调网关与网关推回调均采用 `HMAC-SHA256` + 毫秒时间戳（±300s 校验）+ `Nonce` 去重，Webhook 投递失败按 `0s → 15s → 1m → 5m → 15m → 1h → 3h` 最多重试 7 次。

---

## 快速开始

### 方式一：Docker 部署（推荐）

```bash
# 1. 克隆仓库并构建镜像
git clone https://github.com/qianyubtc/BinancePayTool.git
cd BinancePayTool
docker build -t bpaygate .

# 2. 准备数据目录与配置文件
mkdir -p ./data
cp config.example.env ./data/config.env

# 3. 生成高强度 API_AUTH_KEY 并填入 ./data/config.env
docker run --rm --entrypoint bpaygate bpaygate -gen-key
# 编辑 ./data/config.env，补充 API_AUTH_KEY、BINANCE_API_KEY（只读）、BINANCE_API_SECRET、BINANCE_UID、RECEIVE_LINK

# 4. 启动容器
docker run -d --name bpaygate --restart unless-stopped \
  -v "$(pwd)/data:/data" \
  -p 127.0.0.1:8080:8080 \
  bpaygate
```

### 方式二：源码编译运行（Go 1.25+）

```bash
# 1. 编译单二进制
cd server && go build -trimpath -ldflags="-s -w" -o ../bpaygate . && cd ..

# 2. 生成配置与通信密钥
cp config.example.env config.env
./bpaygate -gen-key   # 将输出填入 config.env 的 API_AUTH_KEY

# 3. 启动网关
./bpaygate -config config.env
```

### 验证首笔订单

```python
import sys
sys.path.insert(0, "sdk/python")
from bpaygate import BPayGate

gw = BPayGate("http://127.0.0.1:8080", "你的_API_AUTH_KEY")
order = gw.create_order(
    merchant_order_id="ORDER-20260001",
    amount="1",
    currency="USDT",
    callback_url="https://your-site.example/webhooks/bpaygate",
)
print("应付金额:", order["pay_amount"])
print("收银地址:", order["pay_url"])
```

打开返回的 `pay_url`，使用另一个币安账号通过 Binance Pay 转入对应精确金额（**USDT 或 USDC 均可**），数秒后收银页即自动切换为已支付并触发商户回调。

> 更多生产部署指南（systemd、Caddy、Cloudflare Tunnel 与内网隔离实践）请参阅 [docs/deploy.md](docs/deploy.md)。

---

## 多语言 SDK 与接入流程

商户接入只需标准三步：**① 调用创建订单 API → ② 展示收银页 / 自建收银弹窗 → ③ 验签接收回调并按 `merchant_order_id` 幂等发货**。

| 语言 | SDK 路径 | 依赖要求 | 完整示例 |
| --- | --- | --- | --- |
| **Go** | [sdk/go](sdk/go) | 零第三方依赖（仅标准库） | [examples/go](examples/go) |
| **Python** | [sdk/python](sdk/python) | 零第三方依赖（仅标准库） | [examples/python](examples/python) |
| **PHP** | [sdk/php](sdk/php) | 单文件引入 | [examples/php](examples/php) |
| **Java** | [sdk/java](sdk/java) | Java 8+ / Gson | [examples/java](examples/java) |

### 协议与研发文档
- **接口协议与状态机**：[docs/protocol.md](docs/protocol.md)（签名规则、字段定义、回填错误码、多账号管理）
- **跨语言签名测试向量**：[docs/test_vectors.json](docs/test_vectors.json)（自研其他语言客户端可直接对齐 5 组官方测试向量）
- **币安 Pay 接口调研记录**：[docs/research.md](docs/research.md)
- **VPS / 反代部署手册**：[docs/deploy.md](docs/deploy.md)

---

## 配置参考

完整配置项与注释见 [config.example.env](config.example.env)（同名环境变量优先级高于配置文件）：

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `API_AUTH_KEY` | *必填* | 商户 API 请求与回调验签共享密钥（`./bpaygate -gen-key` 生成） |
| `BINANCE_API_KEY` / `SECRET` | *必填* | 币安现货 API Key，**仅勾选「允许读取」**并建议绑定服务器出口 IP |
| `BINANCE_UID` | *必填* | 收款账户币安 UID，用于收银页展示与入账校验 |
| `RECEIVE_LINK` | 空 | 币安 App 个人收款二维码解码链接（`https://app.binance.com/...`），配置后启用桌面扫码与手机一键唤起 |
| `CURRENCIES` | `USDT,USDC` | 允许收款币种列表；同时包含 `USDT` 与 `USDC` 时自动启用 1:1 互通核销 |
| `POLL_INTERVAL` | `4` | 币安流水轮询间隔（秒）；接口权重 3000/次、UID 限额 180000/分钟，最低可设 `1` |
| `ORDER_TTL` | `900` | 默认订单有效期（秒，默认 15 分钟） |
| `EXPIRED_GRACE` | `1800` | 过期宽限期（秒），期内到账的精确尾数仍自动确认 |
| `AMOUNT_DECIMALS` | `4` | 唯一金额尾数小数位（2–8，推荐保持 `4`） |
| `SUFFIX_MODE` | `add` | 尾数方向：`add` 向上加尾数 / `sub` 向下减尾数 |
| `SUFFIX_COOLDOWN` | `86400` | 唯一金额冷却时长（秒，默认 24 小时） |
| `TRUST_PROXY` | `false` | 位于 Nginx / Caddy / Cloudflare 后时设为 `true` 以识别真实访客 IP |
| `ALERT_WEBHOOK_URL` | 空 | 可选运维告警 Webhook，推送连续拉单失败与回调积压事件 |
| `DEMO_ENABLED` | `false` | 是否开启 `/demo` 在线体验页（生产收款建议保持 `false`） |

---

## 项目结构

```text
BinancePayTool/
├── server/                 # Go 核心服务端（轮询核销、收银台、多账号、回调重试与完整单测）
├── sdk/                    # Go / Python / PHP / Java 四语言零门槛接入 SDK
├── examples/               # 四语言最小可运行商户接入示例
├── docs/                   # 接入协议、跨语言签名测试向量、调研记录与部署指南
├── deploy/                 # systemd / 反代等部署模板
├── e2e/                    # 端到端验证脚本
├── Dockerfile              # 多阶段 Alpine 极简镜像构建文件（Go 1.25）
└── config.example.env      # 完整配置项模板
```

运行服务端全套测试：

```bash
cd server && go test -v ./...
```

---

## 风险与边界

> [!WARNING]
> 在生产环境部署前，请务必充分理解以下合规与技术边界：

- **账号合规风险**：币安用户协议（Terms §28(c)）原则上限制未经书面同意将个人账户用于商业用途。个人账号运行收款网关存在一定风控不确定性，**请自行评估并承担风险**；建议使用专用收款账号、合理控制频率并定期划转余额，达到一定交易规模后申请企业主体对接官方商户 API。
- **纯只读边界**：本网关仅负责**收款监听与状态通知**，不支持自动退款或代付。如需退款，请根据流水中的付款方信息在币安 App 内手动操作。
- **备注并非必达**：部分转账入口（如部分扫码场景）可能无法填写备注，因此金额尾数始终为第一优先级。
- **少付 / 错额与回填策略**：少付流水不会将订单锁定为终态，订单仍可继续正常支付；回填订单编号必须满足唯一金额或本单备注绑定且处于有效时间窗内，抹零且无备注的转账需由商家人工核对，切勿引导付款方重复转账。
- **密钥与收银链接安全**：币安 API Key 严禁开启交易或提现权限；`API_AUTH_KEY` 具备下单与伪造回调能力，建议将网关部署于仅内网可达的网络环境；若业务侧需把付款方标识（`counterparty_id`）用于账号绑定，请配合独立身份校验。

---

## Roadmap

- [x] 单二进制 + SQLite + Docker 极简部署
- [x] 多收款账号（API 动态管理，独立加密存储与隔离轮询）
- [x] USDT / USDC 1:1 美元稳定币自动互通核销
- [x] 流水拉取失败与回调积压运维告警 Webhook
- [ ] 易支付（epay）协议兼容层（独角数卡等现有发卡/商城系统零代码接入）
- [ ] MySQL / PostgreSQL 外部存储驱动支持
- [ ] 轻量 Web 管理面板（订单检索、手动补单、Telegram 通知）
- [ ] 多商户隔离 Key

---

## 相关项目

如果你更希望使用**纯链上收款**（完全不依赖币安账号），可参考同类开源项目：[BEpusdt](https://github.com/v03413/BEpusdt) · [epusdt](https://github.com/GMWalletApp/epusdt) · [TokenPay](https://github.com/LightCountry/TokenPay)。  
BinancePayTool 与链上收款互补：依托 Binance Pay 站内转账实现 **0 手续费、秒级到账、免选链防转错网**，更适合币安生态内的轻量与高频收款场景。

---

## 支持本项目

如果 BinancePayTool 帮到了你，欢迎点亮 **Star**、提交 **Issue** 或贡献 **PR**。

还没有币安账号的话，使用作者的邀请码 **`QY001`** 注册即可在享受手续费优惠的同时支持本项目持续维护：

- 币安官方注册：<https://accounts.binance.com/register?ref=QY001>
- 备用镜像通道：<https://www.bsmkweb.click/register?ref=QY001>

## License

Released under the [MIT License](LICENSE).
