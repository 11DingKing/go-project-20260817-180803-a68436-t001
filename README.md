# flooddispatch

面向市、区县、储备库与运输队多级协同的汛期应急调拨与灾后防疫消杀调度服务。

一个自包含的 Go 后端服务，覆盖从区县防汛指挥部并发提交紧缺物资需求（抽水泵、救生艇、消毒药剂），到按紧急等级与实时库存原子匹配锁定、生成调拨单流转至储备库确认发货、运输队更新装车/在途/送达节点、道路中断自动回滚库存并转派，再到卫生防疫部门依据退水水位与人口密度由后台定时任务计算消杀优先级、批量派发消杀与饮用水消毒任务、超时自动重派的完整闭环。

## 用途

- **应急调拨**：区县防汛指挥部并发提交紧缺物资需求，系统按紧急等级与实时库存做**原子匹配并锁定**，生成调拨单流转至对应储备库确认发货。同一批物资被多区县同时申请时锁定排他，杜绝超发与重复占用。
- **运输调度**：运输队仅可更新自己承运任务的装车、在途、送达状态；道路中断导致任务失败时，系统自动回滚已锁定库存，并将剩余需求转派给其他队伍。
- **灾后防疫**：卫生防疫部门依据退水水位与人口密度，由后台定时任务计算消杀优先级并批量派发消杀与饮用水消毒任务，超时未完成的自动重派。
- **多级可见性**：各级只能查看本辖区需求、调拨与消杀进度；跨区协调由市级统一裁决。

## 项目形态

持续运行的 HTTP 后端服务，默认监听端口 **52160**。

- 实现接口接入（HTTP handlers）、应用编排（`internal/app`）、领域状态（`internal/domain`）、持久化（`internal/store`，原子事务 + JSON 快照）、后台任务（`internal/epidemic` 定时调度器）。
- 幂等：提交需求支持 `Idempotency-Key`；运输状态重复更新为幂等 no-op。
- 失败恢复：运输任务失败自动回滚库存锁并转派；消杀任务超时自动重派；启动时从快照恢复状态。

## 目录结构

```
cmd/server/      服务入口（main）
internal/app/    应用编排：需求提交、调拨确认、运输状态、失败重派、幂等、种子数据
internal/api/    HTTP 路由与 handlers、多级可见性过滤
internal/allocation/  紧急等级排序 + 实时库存原子匹配与排他锁定
internal/transport/    运输任务状态机、送达兑现锁、失败回滚转派
internal/epidemic/     后台定时消杀调度（优先级计算、批量派发、超时重派）
internal/store/        内存快照存储 + 原子事务 + JSON 持久化
internal/domain/       领域实体、状态枚举与状态迁移校验
```

## 启动方式

```bash
# 本地运行
go run ./cmd/server

# 自定义配置
FLOOD_LISTEN_ADDR=:52160 FLOOD_DATA_FILE=/tmp/state.json \
  go run ./cmd/server
```

配置可通过 `config.json` 或环境变量覆盖（`FLOOD_LISTEN_ADDR`、`FLOOD_DATA_FILE`、
`FLOOD_SNAPSHOT_INTERVAL_SECONDS`、`FLOOD_EPIDEMIC_INTERVAL_SECONDS`、
`FLOOD_TRANSPORT_TASK_TIMEOUT`、`FLOOD_DISINFECTION_TASK_TIMEOUT`）。

## Docker

```bash
# 构建（支持 amd64 / arm64）
docker build -t flooddispatch .

# 运行并映射服务端口
docker run -d -p 52160:52160 \
  -v flooddata:/data \
  --name flooddispatch \
  flooddispatch

# 多架构构建
docker buildx build --platform linux/amd64,linux/arm64 -t flooddispatch --push .
```

Dockerfile 使用 `golang:1.26` 构建、`scratch` 运行，最终镜像只含静态可执行文件，并 `EXPOSE 52160`。

## 主要接口

所有接口前缀 `/api/v1`。请求/响应均为 JSON。身份与辖区通过请求头传递：

- `X-Role`：`city_hq` | `district_hq` | `warehouse` | `transport_team` | `health_dept`
- `X-Scope-ID`：对应角色所属实体 ID（区县/储备库/运输队 ID）

| 方法 | 路径 | 说明 | 角色 |
| ---- | ---- | ---- | ---- |
| POST | `/needs` | 提交紧缺物资需求，原子匹配锁定并生成调拨单（支持 `Idempotency-Key`） | district_hq |
| GET | `/needs` | 查询需求（仅本辖区；市级可见全部） | district_hq / city_hq |
| GET | `/inventory` | 查询储备库库存（含已锁定） | warehouse / city_hq |
| GET | `/allocations/{id}` | 查询调拨单详情 | warehouse / city_hq |
| POST | `/allocations/{id}/confirm` | 储备库确认发货，创建运输任务 | warehouse |
| POST | `/transport/{id}/status` | 运输队更新装车/在途/送达/失败 | transport_team |
| POST | `/roads/blocked` | 上报道路中断，触发失败回滚并转派 | transport_team / city_hq |
| GET | `/disinfection/tasks` | 查询消杀任务（仅本辖区） | health_dept / city_hq |
| POST | `/city/transfer` | 市级跨区协调：将某区未满足需求转派给另一区储备库 | city_hq |
| GET | `/healthz` | 健康检查 | 任意 |

### 请求示例

```bash
# 区县提交需求
curl -s -X POST http://localhost:52160/api/v1/needs \
  -H 'Content-Type: application/json' \
  -H 'X-Role: district_hq' -H 'X-Scope-ID: D1' \
  -H 'Idempotency-Key: req-0001' \
  -d '{"items":[{"material_type":"water_pump","quantity":5},{"material_type":"lifeboat","quantity":2}],"urgency_level":"critical"}'

# 储备库确认发货
curl -s -X POST http://localhost:52160/api/v1/allocations/ALLOC-xxxx/confirm \
  -H 'X-Role: warehouse' -H 'X-Scope-ID: W1'

# 运输队更新状态为送达
curl -s -X POST http://localhost:52160/api/v1/transport/TKT-xxxx/status \
  -H 'Content-Type: application/json' \
  -H 'X-Role: transport_team' -H 'X-Scope-ID: T1' \
  -d '{"status":"delivered"}'

# 运输队上报道路中断
curl -s -X POST http://localhost:52160/api/v1/transport/TKT-xxxx/status \
  -H 'Content-Type: application/json' \
  -H 'X-Role: transport_team' -H 'X-Scope-ID: T1' \
  -d '{"status":"failed","reason":"road_blocked"}'
```

## 输入输出

- 输入：上述 JSON 请求体与角色头。
- 输出：标准 JSON，成功返回 `200`/`201` 并带 `data` 字段；失败返回非 2xx 与 `{"error":"..."}`。

## 测试方法

```bash
go fmt ./...
go mod tidy
go mod verify
go list -mod=readonly -m all
go build ./...
go test -timeout=120s -count=1 ./...
```

测试不依赖任何运行中的外部服务，全部使用内存快照存储。
