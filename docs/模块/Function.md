# Function：可调用计算与运行定义

状态：完整设计与首批实现并行维护。用户于2026-11-07确认Python执行，2026-11-08扩展JavaScript/Go及当前态事务写入。三语言纯计算、源码工具和草稿执行保留；本批新增声明范围的dataWrite正式调用，草稿写入禁止。源码、运行器及类型协议以本文为主，分项测试与真实集成状态见[项目总览](../项目总览.md#当前实现与验证2026-11-06)，任务和权限引用所属专题。

## 1. 用途与边界

Function 提供可调用的查询、计算或外部能力。建议默认用于查询与计算；读写权限及外部副作用必须显式声明，不能因为名称是 Function 就认定只读、确定性或可安全重试。

Metadata 的 function 模块保存一份当前定义、输入输出及实现引用，不设置业务 version。Execution 管理调用与任务，Worker 执行代码。具有业务效果的操作可由 [Action](Action.md) 组织并引用 Function；平台采用 Go 不限制函数实现语言。

组织归属及中文名称解析规则见 [组织与隔离](../组织与隔离.md)。用户按中文 name 维护和选择 Function、Schema 和 Enum，内部定义引用使用稳定 ID；输入输出按中文参数名编辑，再映射已声明的运行器参数键。运行身份、制品读取及数据访问固定在已验证的租户上下文内，下文内部清单不要求用户手填 ID。

## 2. 定义与运行清单

### Enum参数（2026-11-08）

用户确认的Enum使用闭环覆盖Function及直接源码/绑定Action的字符串输入输出。定义仅保存稳定 `enumId`，中文编辑、默认值和运行输入选择服务端当前选项；源码仍接收和返回业务 `code`，无需在源码内使用标签。运行器开始前校验输入，正常结束后校验输出，旧/新调用和历史结果复核纳入当前Enum依赖；Enum变化不能借原幂等键读取过期上下文结果。参数稳定ID和三语言入口保持原协议。

绑定Action与Function须引用相同Enum并保持原签名一致；各自参数ID仍独立，不用派生标签或摘要替代稳定绑定。草稿依旧要求已保存及匹配ETag，Enum选项属于服务端只读元数据，保存前剔除。编码、新写废弃值、默认值依赖保护和选项预算唯一见[Enum实际协议](Enum.md#当前实现协议2026-11-08)，不重复定义第二套规则。

### 调用字段迁移

在工作台的「写入字段绑定」可为 Action、Function 的每个写入对象选择脚本字段，并为每个字段指定当前写入目标。例如将 `fieldBindings` 设置为 `{"原字段ID":"新字段ID"}` 后，同一份源码继续提交原键，事务写入新列。键和值均按稳定 ID 比较。每项可绑定 1 至 64 个脚本字段，目标须各不相同、属于当前模型且可写。相同字段用自身 ID 建立绑定。替换已有字段时核对数据类型、精度、小数位、枚举和文件种类。

Execution 对同步及后台写计划的 `values`、`match.values`、`valueRefs` 使用同一映射，越界会拒绝整笔计划。Data 再核对目标字段和实际行列权限。旧调用定义可继续使用模型级声明，字段变更时保守阻断。发布字段绑定后可继续替换目标或缩减原脚本键集合。租户内当前定义及已保存草稿对目标字段的引用都会计入退役、扩型和物理删除检查。

记录读取声明可以在同一模型及实例参数下替换或缩减字段。作者在同一草稿中更新源码里的读取键。已绑定 Action 的 Function 必须保持双方的参数及完整读写声明匹配。若多个 Action 共用原 Function，先发布带新声明的替代 Function，再逐一将 Action 的实现和声明切换并发布，最后迁移原 Function。正在执行的旧计划仍须通过当前定义摘要及授权复核。上线本协议需配套升级 Metadata、Execution 和 Data。

### 声明范围的事务写入（2026-11-08）

Function及直接源码Action可以使用`sideEffects=dataWrite`，并在正文声明 `dataWrite`。每份声明包含 1～32 个不同目标，每项只能指定 `schemaId` 或 `linkId`。Schema 允许 `create/update/delete/upsert`，托管 Link 允许 `create/delete`。不接受bulk操作名称，SDK批量方法展开后沿用对应基本操作声明。保存时按目标及操作排序。草稿和发布都验证目标为同租户当前生效定义，目标登记为定义依赖。`none`及`externalWrite`不得附带该声明，`externalWrite`仍不执行。实际合约见[事务契约](../../contracts/transactions.go)和[定义契约](../../contracts/model.go)。

声明限定代码可以提出的写入范围，不授予业务权限。正式调用仍要求原用户会话、定义调用资格及每条操作当前有效的行列写权限；MCP及外部Bearer不能运行dataWrite定义，其调用目录不暴露这类可调用项。绑定Action与Function的副作用、写入目标及操作集合必须完全相同，中文输入输出签名仍按原规则一致。权限主说明见[权限设计](../权限/权限设计.md)。

工作台“实现声明”可选择副作用，并按中文对象名称配置写入范围和四种操作，保存稳定Schema ID。切换回纯计算会清除写入声明；默认模板同时切换入口参数，自编源码保留原文，由作者调整签名。已生效定义锁定输入输出结构、副作用、写入目标模型及操作，可通过草稿更新源码、语言、入口和超时。对象字段绑定和记录读取字段可按[调用字段迁移](#调用字段迁移)调整。数据写入草稿的试运行按钮禁用，后端同样拒绝；纯计算草稿行为保持原规则。

SDK入口为Python的`def main(inputs, ctx)`、JavaScript的`function main(inputs, ctx)`、Go的`func Main(inputs map[string]any, ctx *OntologyContext) (map[string]any, error)`。Python/JavaScript通过`ctx.data`调用，Go通过`ctx.Data`调用下表方法；只暂存受控计划，不读取数据、不立即写入、不返回生成ID，也不向容器传入Cookie、数据库或服务凭据。输入输出仍使用中文参数键，SDK的Schema、字段及实例引用使用稳定ID。后续操作需要前项实际结果ID时可使用下述结果引用，不以create方法返回ID串联操作。

2026-11-16按用户确认的建议补齐三语言SDK的结果ID引用构造，复用Data已有的有界`valueRefs`协议，实际引用约束唯一见[数据读写](../数据读写.md#事务内结果id引用2026-11-15已实现2026-11-16实库通过)。Execution共享DTO保留原始引用计划并按原键核对，仍逐项受双方dataWrite声明及原用户授权约束；无需新增数据库迁移。

| Python / JavaScript 方法 | Go 方法与参数 |
| --- | --- |
| `create(schemaId, values, clientKey, value_refs=None)` / JS `valueRefs={}` | `Create(schemaID, values, clientKey, valueRefs ...map[string]OntologyResultReference)` |
| `update(schemaId, id, values, ifMatch, clientKey, value_refs=None)` / JS `valueRefs={}` | `Update(schemaID, id, values, ifMatch, clientKey, valueRefs ...map[string]OntologyResultReference)` |
| `delete(schemaId, id, ifMatch, clientKey)` | `Delete(schemaID, id, ifMatch, clientKey)` |
| Python `upsert(schemaId, match, values, ifMatch, clientKey, conflict_policy="check", value_refs=None)` / JS `upsert(schemaId, match, values, ifMatch, clientKey, conflictPolicy="check", valueRefs={})` | `Upsert(schemaID, match, values, ifMatch, clientKey, conflictPolicy, valueRefs ...map[string]OntologyResultReference)` |
| `bulk_create(schemaId, items)` | `BulkCreate(schemaID, items)` |
| `bulk_update(schemaId, items)` | `BulkUpdate(schemaID, items)` |
| `bulk_delete(schemaId, items)` | `BulkDelete(schemaID, items)` |
| Python `bulk_upsert(schemaId, items, conflict_policy="check")` / JS `bulk_upsert(schemaId, items, conflictPolicy="check")` | `BulkUpsert(schemaID, items, conflictPolicy)` |

`values`以字段ID为键；`match`为`{id}`或`{indexId,values}`。批量`items`使用`clientKey`及对应的`values/id/ifMatch/match`，不产生独立事务。Go使用`OntologyMatch{ID,IndexID,Values}`和`[]OntologyWriteItem`，其中Match为`*OntologyMatch`，Values为`map[string]any`；Go策略空字符串等同`check`。`ifMatch`必须是带双引号的强ETag，覆盖仍要求额外授权；int64/decimal继续保持字符串。SDK无返回值；任一SDK计划错误都会使调用失败，即使业务源码捕获异常也不能提交剩余计划。

新增末尾引用参数可省略，旧调用保持兼容。Python单项用`value_refs`、JavaScript用`valueRefs`，内容均为`{UUID字段ID: {clientKey: "前项"}}`（Python的`clientKey`须为字符串键）；批量条目统一使用`valueRefs`，支持引用同一批量数组中更早的create/upsert项。Go为`map[string]OntologyResultReference{字段ID: {ClientKey: "前项"}}`，批量条目用`OntologyWriteItem.ValueRefs`；可变参数只接受零或一个map，多传会使整次调用失败。单项可传空`values`（Go可传nil）只构造引用，批量非空引用时可省略values。

SDK复制引用以免暂存后原map修改影响计划，并拒绝未知、自身、前向及update/delete来源、字段名称绑定、额外选择器，以及与values/match.values的同字段冲突。SDK不知道字段真实类型或当前权限，Data仍在提交处校验UUID类型、字段/行授权及并发条件。下面是Python构造示例，`订单SchemaID`等须由作者替换为真实稳定ID，不能直接运行这些占位值：

```python
ctx.data.create(订单SchemaID, {订单代码字段ID: inputs["代码"]}, "master")
ctx.data.create(明细SchemaID, {数量字段ID: "1"}, "detail",
                value_refs={主记录UUID字段ID: {"clientKey": "master"}})
```

该引用只赋值UUID属性，不建立Link事实。真实容器、Data事务及丢失响应恢复的分项实测见[项目总览](../项目总览.md#当前实现与验证2026-11-06)。Go运行器须显式重建并部署可信镜像后才具备新SDK；普通启动和请求不自动构建镜像。

执行先运行脚本并校验输出，再将最多100条展开操作交给Data在单事务内提交，任一操作失败回滚整批；不在数据库事务内运行脚本。没有暂存任何写项时仍可正常完成计算。实际支持的存储与事务范围见[数据读写](../数据读写.md)，不支持的组合明确拒绝，不拆成多次非原子调用。

执行状态`committing`表示事务结果尚未确认，不能展示为成功，也不交付函数输出。页面冻结原参数，允许核对状态或使用原幂等键POST恢复同一次提交；恢复不重新运行脚本。请求派发后遇到定义变化、403或网络错误仍保留原键、输入及未确认状态，隐藏业务输出与诊断；只有服务端权威终态释放参数，不提供换键重新起跑。恢复现场仅保存在当前页面内存，离开页面或整页刷新后不会自动恢复，也不将输入、会话或CSRF写入浏览器存储；未确认事务必须先核对，不能刷新后以新键重复提交。公开`transaction`仅含`status/committed/operationCount`状态摘要，不包含历史业务行值。服务端能力接口`dataWriteTransactions`为真时才允许打开写入正式调用；容器、Data事务或持久准备记录未就绪时明确不可用。恢复、提交不确定性及结果授权以[执行与调度](../执行与调度.md)为主。

### Action 读取当前记录

无副作用的独立源码 Action 和绑定 Function 的 Action 均可声明 `recordRead: {schemaId, instanceInputId, fieldIds}`。模型须是已关联的平台托管 Schema；先保存一个无默认值的必填 UUID 输入，再按稳定 ID 选择最多 16 个字段。只支持浏览器会话调用当前态。输入名「当前记录」是保留名，Python、JavaScript 和 Go 沿现有输入协议以该名称取得按字段 ID 索引的 JSON 对象。长正文和超过 32 KiB 的记录快照拒绝读取。

Execution 在启动前通过 Data 预取授权字段。容器仅收到字段值，Execution 持久化快照摘要供复核。只读调用重放和读取历史结果会重新校验权限、记录 ETag 和字段值的摘要，记录变更后须重新调用。草稿试运行、外部连接、任意动态查询及跨来源读取均不提供记录上下文。

绑定实现时，Action 和源码 Function 各自声明 `recordRead`。两者须指向同一托管模型、同一字段集合，以及签名中同名的必填 UUID 参数。`instanceInputId` 引用各自的输入 ID。Function 直接填写读取模型，Action 须将它列入关联对象。单边声明或声明不匹配会阻断发布和执行。声明读取的 Function 只可由匹配的已生效 Action 调用。

#### 读取后更新同一记录

独立源码或绑定 Function 的 Action 可同时声明 `recordRead`、`sideEffects=dataWrite` 及同一 Schema 的单项 `update` 写入能力。每次调用可暂存一次更新，记录 ID 必须与读取参数一致。三语言沿用现有 update SDK 签名，If-Match 参数可传完整带引号的占位字符串 `"current-record"`，Execution 持久化计划前以实际读取的强 ETag 替换该参数。Data 在事务内验证并发凭证与当前写入权限，提交前复核读取授权。状态查询与原请求重试复用持久化计划和原事务回执，避免脚本重跑。

### 托管关系写入

同一计划可以把前项创建的对象同时用于 UUID 字段和关系端点。关系端点无效时，前面创建的对象一起回滚。Data 已提交但响应丢失后，Execution 可用持久化的原计划核对回执。核对期间撤销关系创建权限会阻止交付，恢复权限后可用原调用 ID 取得结果。[执行与调度](../执行与调度.md)

Python 和 JavaScript 使用 `ctx.data.create_link(linkId, source, target, clientKey)` 与 `ctx.data.delete_link(linkId, id, ifMatch, clientKey)`。Go 使用 `ctx.Data.CreateLink(linkId, source, target, clientKey)` 与 `ctx.Data.DeleteLink(linkId, id, ifMatch, clientKey)`，端点类型为 `OntologyLinkEndpoint{ID, ClientKey}`。Python 和 JavaScript 端点为 `{id}` 或 `{clientKey}`，后者指向已暂存的 create 或 upsert 结果。删除使用已知关系实例 ID 和带双引号的强 ETag。

时间型托管关系的创建须显式携带区间：Python/JavaScript 为末尾可选参数 `validity={"validFrom":"2026-12-13T08:00:00+08:00","validTo":"2027-01-01T00:00:00Z"}`；Go 为末尾可选 `OntologyLinkValidity{ValidFrom: "...", ValidTo: "..."}`。开始必填、结束可空，普通关系不接受时间输入。SDK仅复制逻辑输入，不读取当前时间或查询关系；Data仍按当前定义、授权及完整区间重叠约束原子提交。省略区间的旧调用仅适用于普通关系；时间型会明确拒绝。有效期更正当前通过关系事实HTTP入口完成，运行器暂无更正区间计划。语义见[托管关系有效时间](Link.md#托管关系有效时间)。

对象操作与关系增删共用 100 项预算和唯一 clientKey；删除旧边、写对象、创建新边复用同一 Data 事务。根定义与实际实现须分别声明每项关系写入，运行者仍须拥有当前关系操作及两端记录权限。已声明关系参与停用与删除依赖检查。当前记录读取后的单项更新仍限原记录。运行器不返回边 ID 或业务记录，状态恢复使用原计划。Go 部署须同步更新可信运行器镜像。普通边约束见 [Link](Link.md#当前关系数据库实现2026-11-07)。

读取涉及的当前会话、行列授权、声明范围、结果交付和撤权由[权限设计](../权限/权限设计.md)统一确定，不能仅在SDK方法中检查。预取数据是读取时的值，不保证提交时仍有效；读取后写入须沿Data并发凭证及明确的前置条件检查，不把预取、脚本和写计划提交描述为一笔数据库快照事务。对应跨服务身份及隔离协议由[执行与调度](../执行与调度.md)维护。验收需分别覆盖三语言真实容器、真实Data事务、越权/撤权、并发变化和未知提交恢复，不能只以生成JSON计划通过视为完成。

### 首批Python运行协议（2026-11-07已实现）

实际类型见[运行契约](../../contracts/execution.go)。Function正文中的可选`runtime`也用于[Action的直接源码模式](Action.md#直接源码与绑定调用2026-11-07)。本节记录先行Python纯计算协议：`language=python`，`source`为不超过64 KiB的UTF-8源码，`entrypoint`为普通Python函数名（默认示例`main`），`timeoutSeconds`为1～30秒；JavaScript和Go扩展见下文。未配置可执行实现的既有定义继续可以登记；登记不表示可调用。纯计算使用`sideEffects=none`，声明事务写入按上节另行配置；不支持第三方依赖安装、文件制品加载、用户指定镜像或联网访问。内联源码与`artifactRef`或`functionId`不能同时配置。

输入和输出各最多256个参数，支持string、text、longtext、uuid、int64、decimal、boolean及timestamp标量，不支持Enum引用、存储映射或复杂对象/数组参数。每次输入和输出分别受256 KiB总预算约束，不能将单字段longtext上限理解为本接口的请求预算。

源码作为所属定义的一部分，经草稿和发布更新；不要求修改或重新编译平台Go服务。已生效Function及直接源码Action允许更新runtime源码、入口和超时，输入输出签名、副作用及已绑定实现继续沿结构变更限制；未绑定Function或产物的既有纯计算或已声明范围的写入定义可补充源码，Action直接源码与绑定Function两种模式不能互相切换。发布后新调用使用新实现，已开始调用保持本次源码快照；历史结果与当前定义不兼容时拒绝读取，具体规则见[执行与调度](../执行与调度.md)。每个定义仍只有一份当前态及最多一份草稿，不新增业务version或旧定义选择入口。

入口接收并返回字典，键使用当前定义声明的中文参数名。HTTP输入和输出仍用稳定属性ID，由Execution按本次定义快照映射，用户不填写ID。未声明键、类型不符、缺少必填值或非法空值明确失败；int64、decimal仍以字符串无损传输，代码需自行使用`int`或标准库`decimal.Decimal`计算并转换回字符串。参数中文名变更不会自动改写Python源码中的字符串引用，作者须同步检查源码；已有绑定Action时还须保持双方签名一致。以下为用户代码示例：

```python
def main(inputs):
    return {"字符数": str(len(inputs["正文"]))}
```

运行器使用部署方配置的Python 3.12镜像，启动时解析为实际本地镜像ID后执行；请求不能指定镜像、Docker参数或宿主命令。每次调用使用独立容器、非root用户、只读根文件系统和有限临时目录，关闭网络、移除Linux capabilities，限制CPU、内存、进程数及时间；不挂载宿主目录，不传入平台数据库或服务凭据，不降级到宿主Python。容器限制属于本地开发与受控代码的首批隔离措施，不据此认证恶意多租户代码沙盒或生产隔离。

#### Python 容器启动确认

三种语言均在通过隔离检查后并行检查并回收过期容器、解析本地镜像。两项检查都要完成，回收未确认、镜像不可用或上下文已取消均不进入计算。镜像检查失败时仍等待回收结束，两个检查都失败时优先报告回收错误。每次调用仍使用独立容器，沿用原超时和资源预算。可由服务管理员启用[本机 Docker 状态查询](../../services/execution/README.md#可选的本机-docker-状态查询)，也可单独选择在同一端点启用[本机容器创建](../../services/execution/README.md#可选的本机容器创建)。这两项都不能由源码或调用参数设置。本机创建模式下，强制删除回执不明时需要复查同一容器，不能仅因删除命令超时就认定容器已退出。计时范围见 [Execution 服务](../../services/execution/README.md)。

独立容器中的固定 Python 包装程序先向标准输出发送一个就绪字节（`0x06`），Execution 收到确认后才通过标准输入送入源码、入口、操作和参数。就绪字节不计入结果预算，也不出现在函数返回值中。JavaScript 与 Go 仍沿用各自的运行协议。

首次启动时若调用原截止时间还剩至少 4 秒，等待就绪 2 秒仍无响应，运行器终止启动进程并核实容器已清理。此时若调用仍有效、输出未超预算且剩余至少 1 秒，允许以同一镜像 ID、隔离条件和原截止时间换一个新容器，最多一次。无确认即退出、确认字节异常、已开始发送输入、取消或清理未确认均不会触发本次调用内的替换。清理未确认时继续阻断新计算，等待回收确认。任务级租约及重试另见[持久任务](../执行与调度.md#job-01-首批持久计算任务)。

2026-11-08安全加固代码另将默认执行模式设为 `sandbox`（`ONTOLOGY_EXECUTION_ISOLATION` 留空时同样适用），要求专用rootless Docker、已登记runsc及cgroup v2 CPU/内存/PID预算。就绪和实际调用均检查条件，每次创建显式选择 `--runtime=runsc`；缺少条件明确不可用，不回退runc。仅受控本地开发可显式选择 `trusted` 使用既有Docker，开发脚本和真实容器测试显式采用该模式。未知模式拒绝；检查通过只表明部署条件满足，不代表恶意代码隔离或生产安全已验收。运维准备及现网发布状态见[部署与运维](../部署与运维.md#后续安全加固代码尚未部署)。

标准输出、标准错误和异常堆栈不作为公共结果返回；只接受受限JSON输出并按声明类型再次校验。容器中的Python print不构成业务结果。代码摘要、实际镜像ID和本次定义快照由Execution保存用于核对；结果、重试和清理规则以[执行与调度](../执行与调度.md)为准。工作台分别提供当前定义运行与下文已保存草稿试运行，二者不互相替换代码。

### 独立源码编辑（2026-11-07用户确认）

Function与直接源码Action分别在自己的定义编辑页维护源码，编辑一个定义不修改另一个定义。Action仍可选择绑定已生效Function，绑定模式沿用被引用函数的实现，不产生一份可独立修改的复制源码；两种模式的约束见[Action](Action.md#直接源码与绑定调用2026-11-07)。

源码区使用本地CodeMirror Python编辑器，提供语法高亮、行号、自动缩进、括号补齐、撤销/重做及自动补全；`Ctrl+Space`可主动打开候选。补全包含Python常用语法、内建函数及当前定义声明的中文输入/输出参数，参数变化后更新候选；只有显式编辑才改变源码，参数改名不会自动改写已有字符串引用。补全基于浏览器本地语法与参数声明，不提供服务端Python环境的类型推导、第三方包分析或语言服务器。

源码、入口与超时一起保存草稿并发布，“运行当前定义”始终读取服务器当前生效定义。保存、发布或恢复结果尚未确认时，编辑器与同页表单一起禁用；浏览器重新载入服务端内容时同步更新源码。JavaScript和Go接入后的共同编辑边界见下文，不把仅完成高亮等同于运行器已就绪。

### Python调试与草稿试运行（2026-11-08已确认）

本批按用户确认补齐语法错误标记、行列定位、代码格式化、参数改名后的源码引用提醒，以及已保存草稿试运行和常用测试样例。实现和分项验证状态统一见[项目总览](../项目总览.md#当前实现与验证2026-11-06)。

语法检查与格式化使用固定`@astral-sh/ruff-wasm-web@0.17.4`，在浏览器Worker中本地解析Python源码，目标语法为Python 3.12；WASM构建产物约10.1 MB，gzip约3.76 MB，静态资源随前端构建提供，在第一次检查时按需加载，不从外部CDN取代码。工具不执行用户代码，不请求宿主Python，也不安装用户依赖。格式化采用88列、4空格缩进、LF换行并保留引号风格，保留注释和字符串语义，不重排导入或自动修复规则；源码不合法时保留原文并提示诊断。格式化是可撤销的显式编辑，需要保存草稿后才用于草稿试运行。编辑器工具的语法判断不替代容器中实际Python 3.12的执行校验；语言环境、导入模块、运行时类型及业务结果仍以Execution为准。工具加载或处理失败可重试，不伪报已通过检查，过期的检查和格式化响应不能覆盖新编辑。

本次页面编辑期间的输入、输出改名按稳定参数ID识别；编辑器提示源码中仍引用的旧中文名称及所在行，由作者确认修改，不自动全局替换字符串或改写程序逻辑。该提示辅助检查直接字符串引用，不保存跨页面的参数名称历史，不承诺覆盖动态拼接、别名、反射或所有执行路径。

“试运行草稿”只执行服务端已保存的草稿，未保存的编辑必须先保存。调用携带该草稿的`draftEtag`，服务端按稳定定义ID读取并精确匹配；不接收任意客户端定义或源码替换。试运行保持独立执行记录，受同样的输入输出、超时、容器隔离及纯计算限制，不发布草稿、不替换当前定义；此后的普通调用继续使用当前代码。绑定Action的草稿试运行使用被引用Function的当前生效实现，不隐式选择其草稿。权限和结果可读边界分别引用[权限设计](../权限/权限设计.md#草稿试运行与测试样例2026-11-08)和[执行与调度](../执行与调度.md#草稿试运行2026-11-08)。

Function与Action正文可选保存`testCases`，每项为`{id,name,input}`，`input`使用该定义输入参数的稳定ID；工作台按中文参数填写。最多10项，总JSON不超过64 KiB，名称最多80个Unicode字符且在该定义内唯一。样例允许部分输入，运行时仍执行必填、默认值、空值和声明约束检查；只接受已声明输入ID及对应标量传输类型，int64/decimal继续使用字符串。样例随定义草稿保存、随发布成为当前定义的一部分，按定义读写权限共享，不是用户私有数据，也不写入浏览器localStorage；样例输入不会自动运行或变成Python默认参数。

Execution可返回受控的源码诊断，字段为`code`、固定公共`message`、从1开始的`line`及可选`column`、`endLine`、`endColumn`。语法诊断列号按Python的Unicode码点计数，不按UTF-8字节或浏览器UTF-16索引计数；运行异常仅定位源码行。坐标须在本次源码范围内，语法和运行失败均不返回原始异常文本、堆栈、源码片段、文件路径、标准输出或标准错误。具体响应仍以[运行契约](../../contracts/execution.go)为准。

### JavaScript与Go扩展（2026-11-08已确认）

用户要求将JavaScript与Go同时加入Function和直接源码Action，包含各语言源码编辑、语法高亮、自动补全，以及当前态和已保存草稿执行。本节维护本轮已实现的源码与运行器协议；前端、真实容器、跨服务HTTP及文档验证分别记录在项目总览，不以语言下拉选项代替执行结果。实际协议以[运行契约](../../contracts/execution.go)和服务说明为准。

已确认沿用`runtime.source`、`entrypoint`、`timeoutSeconds`及唯一当前态/草稿流程；语言标识为`python`、`javascript`、`go`，不把`js`作为静默别名或退回Python。源码继续限制为64 KiB，超时为1～30秒；API须显式提供合法入口和超时，不从源码自动发现入口。入口名为1～64字符的ASCII普通函数标识，不能以双下划线开头或使用所选语言的保留名称；入口接收并返回中文参数名为键的JSON对象，HTTP与测试样例继续绑定稳定参数ID，int64和decimal必须使用字符串。语言本身不授予数据或网络权限；正式dataWrite仅使用上文声明范围的计划SDK，不开放数据读取、联网、第三方依赖安装、任意镜像或外部副作用。绑定Action仍使用被引用Function当前实现和调用权限。

JavaScript采用Node 22容器执行同步普通函数，默认入口`main`；仅提供ECMAScript内建对象及静默`console`，不开放Node模块、`require`或`process`，不接收ES模块、npm依赖或Promise结果。Go使用隔离容器内的Go 1.26.10标准工具链编译并执行单文件`package main`源码，入口签名为`func Main(inputs map[string]any) (map[string]any, error)`，默认`Main`，可使用标准库import；`main`、`init`及语言关键字不能作为入口。Go源码不调用宿主编译器，不联网解析或下载模块。两种语言与Python共用执行记录、幂等、输入输出检查、草稿ETag及结果交付复核；编译也属于受限执行，不以编译成功代替函数输出或权限验收。以下为本轮已确认的用户源码示例，实际容器执行结果单独验证：

```javascript
function main(inputs) {
  return { "字符数": String([...inputs["正文"]].length) };
}
```

```go
package main

import (
    "strconv"
    "unicode/utf8"
)

func Main(inputs map[string]any) (map[string]any, error) {
    return map[string]any{"字符数": strconv.Itoa(utf8.RuneCountInString(inputs["正文"].(string)))}, nil
}
```

输出按公共标量协议检查，不能利用JSON序列化将非有限数值、BigInt、undefined、函数或Promise静默转换成另一种业务值。Go入口返回非nil错误或任一语言抛出异常时，公共结果只包含受控错误与合法源码坐标，不返回原错误消息、堆栈、源码或编译器完整输出。

镜像只由部署方配置：`ONTOLOGY_PYTHON_IMAGE`沿用Python镜像，`ONTOLOGY_JAVASCRIPT_IMAGE`默认`node:22-alpine`，`ONTOLOGY_GO_IMAGE`默认管理员构建的`agentforge-go:1.26.10`。Go专用镜像包含可信启动器和只读预热标准库缓存，每次编译将缓存复制到本次独立临时目录，不跨调用共享可写缓存；构建和使用步骤唯一见[Execution服务](../../services/execution/README.md)。请求不自动拉取镜像。能力接口按实际可用语言报告，单一镜像不可用时明确拒绝该语言请求，不阻断已就绪语言，也不退回另一种实现。

已确认按语言设置固定预算：Python和JavaScript为1 CPU、128 MiB内存、64个进程/线程及8 MiB不可执行tmpfs；Go编译执行为1 CPU、768 MiB内存、128个进程/线程及384 MiB可执行tmpfs。Go临时目录允许执行本次编译的二进制，其根文件系统仍只读，容器仍非root、无宿主挂载和平台凭据、网络关闭。工作台模板初始超时为Python/JavaScript 5秒、Go 30秒，编译、缓存准备和用户计算共用本次配置时限；不因编译消耗时间而额外延长用户运行。资源与工具最终实测结果见项目总览，以上限制不表示生产恶意代码隔离验收。

编辑器切换语言时必须保留或明确确认替换已有源码，不能直接用另一语言模板覆盖用户代码。三种语言都提供对应语法高亮、基础语法/局部变量及中文参数键补全；这些候选来自本地语法和声明，不承诺完整类型推导或第三方包语言服务器。改名提醒继续只检查本次页面内的字面量参数引用，不自动重写程序。

Python保留上文Ruff工具；JavaScript使用本地Worker中的`prettier@3.9.10`及其Babel/estree解析器进行语法检查和保留注释的格式化，不eval用户源码。Go本地CodeMirror只提供语法辅助提示，显式“检查语法”和“格式化代码”使用Execution容器内的Go标准库`go/parser`与`go/format`，格式化与`gofmt`同源，不将编辑器语法树当作Go编译结果。工具仅解析/格式化，不执行用户函数；类型、导入是否存在、入口签名和业务输出须通过实际试运行验证。

Go工具协议为`POST /execution/source-tools`，请求`{definitionId,operation,runtime}`，`operation`为`check`或`format`，返回`{source,diagnostics}`。工具要求已存在的同租户Function或Action，从Metadata核实真实类型并要求当前`definition.edit`；新定义先保存草稿建立稳定ID，再使用Go检查和格式化。不要求invoke资格，不能以工具接口执行程序；工具不保存或发布源码，不生成执行记录，与执行共用并发槽位，使用10秒固定时限及64 KiB源码预算，不由请求的函数超时延长。公共机制及资格以[权限设计](../权限/权限设计.md#多语言源码工具2026-11-08)为唯一来源。

各语言公共诊断统一为从1开始的源码行及Unicode码点列；运行器须将Node或Go工具的内部坐标规范化后才公开。诊断只定位对应源码快照，过期检查、更换语言或新编辑后的结果不得覆盖当前代码。原始工具错误、进程输出和容器路径不作为源码工具结果返回；失败保留原文，不伪报格式化或校验已通过。

### 完整运行清单候选

| 内容 | 需要说明的行为 |
| --- | --- |
| id、tenantId、categoryId、groupId | 稳定标识及组织归属 |
| name、labels、description | 主展示名及说明 |
| input、output | 类型、必填、约束、Enum 引用及计量单位 |
| runtime、entrypoint | 运行方式、语言/运行时版本、入口 |
| artifactRef、运行依赖 | 当前代码制品摘要与实际执行环境，能关联到运行记录 |
| timeout、resources | 超时及 CPU、内存等资源要求 |
| permissions、sideEffects | 按[权限设计](../权限/权限设计.md)声明能力要求/策略绑定；说明数据范围、外部系统写入及可重试条件，不作为独立允许名单 |

输入输出复用 [Schema](Schema.md) 的属性语义和 [Enum](Enum.md) 引用。计量参数采用受控单位及明确转换规则，不能将单位不同的裸数直接传入计算。多语言调用同样需要 int64、decimal、时间、二进制的无损表示。

Schema 计算属性的轻量公式使用受限表达式，由 Data 查询/写入计划批量执行；计算策略及依赖规则见 [Schema](Schema.md)。复杂计算可显式引用纯 Function 用于后台物化，但不能在 Data 的查询中按每行远程调用 Function，也不能在同步写事务中运行任意脚本。可物化函数的输入依赖、权限范围及确定性必须可验证，更新实现时检查并失效所有依赖结果；外部数据、当前时间及随机结果不能伪装成仅由声明字段决定的值。

以下以直流电路的功率计算为例，示例字段尚未构成最终 API：

```json
{
  "id": "c55cdfc1-1863-476f-9a89-98c6e2820061",
  "tenantId": "56a79c34-5f02-4836-a809-42a7e3110c21",
  "categoryId": "49346208-cf9c-486b-9982-782ab3f3ea49",
  "groupId": "764cc48e-995e-4edc-b148-6cb8f4eba310",
  "name": "计算直流功率",
  "description": "按直流电压与电流计算功率",
  "input": {
    "voltage": {"name": "电压", "dataType": "decimal", "quantityKind": "voltage", "unit": {"system": "UCUM", "code": "V"}},
    "current": {"name": "电流", "dataType": "decimal", "quantityKind": "electricCurrent", "unit": {"system": "UCUM", "code": "A"}}
  },
  "output": {
    "power": {"name": "功率", "dataType": "decimal", "quantityKind": "power", "unit": {"system": "UCUM", "code": "W"}}
  },
  "runtime": {"kind": "script", "language": "python", "version": "3.12", "entrypoint": "power:calculate"},
  "artifactRef": "artifact:sha256:8a6f7c91d3e2504b7f19c662a5d9e808c4b0f3676e2d8a5c990c3f1e67b2a4d0",
  "sideEffects": "none",
  "timeoutSeconds": 5
}
```

制品引用在生效时需解析到确定的代码内容及依赖，任务开始时记录实际摘要。更新代码后修改当前 artifactRef，新开始的任务使用新实现，已开始任务不更换制品；摘要用于定位字节内容，不成为 Function 定义版本或旧定义调用入口。示例中的 Python 运行时版本仍需保留，是执行环境信息，不是业务 version。副作用声明需要配合实际权限和隔离措施执行。

用户按“电压”“电流”填写并读取“功率”，示例 voltage/current/power 只表达内部运行器适配键；输入、输出各自在自身范围校验中文参数名唯一，代码入口 power:calculate 保持实际制品约定，不要求改成中文函数名。

## 3. 多语言实现建议

| 方式 | 执行方式 |
| --- | --- |
| 脚本包 | Python、JavaScript 等运行器按内容摘要加载代码及锁定的依赖 |
| 容器 | 按约定入口与协议执行 Go 等编译语言或带专有依赖的实现 |
| 外部服务 | 通过 HTTP/gRPC 调用已有计算服务 |

Python已先行实现，JavaScript和Go按上文用户确认的纯计算源码协议接入；本节脚本包分发、用户自定义容器、外部服务及第三方依赖仍为后续扩展，不因新增语言运行器就视为交付。制品按内容摘要分发与缓存，依赖固定到可核对内容；大输入、输出可使用存储引用，保证执行记录仍能定位内容及保留期限。

运行器按代码可信程度限制 CPU、内存、执行时间、文件和网络权限，业务凭据按调用身份提供，任务工作目录相互隔离。容器本身不等于完整沙盒。具体资源、租约、故障恢复和任务隔离验收见 [执行与调度](../执行与调度.md)。

## 4. 调用流程与接口边界

直接 invoke、仅供指定 Action 内部调用、原调用者/运行身份及输入输出权限的候选规则统一见[权限设计](../权限/权限设计.md)第 7 节。获准调用不自动授予函数全部数据访问能力，sideEffects 声明也不替代受限凭据和实际隔离；相关后续验收引用 AUTH-04、AUTH-07～AUTH-09、AUTH-14。

建议流程：按中文名称选择并绑定 ID → 按 ID 读取当前定义 → 验证调用权限和输入类型/单位 → 提交任务 → 实际开始时解析当前定义及依赖并重新校验 → 保存本次执行内容及制品摘要 → 运行、校验输出并保存结果。已绑定调用沿用原 ID 并检查当前状态，不按旧中文文本重新选取同名定义。

完整方案建议Function与Action支持同步和异步调用，共用权限、任务及重试语义；当前开放同步纯计算及上文正式事务写入，草稿仍仅纯计算。同步等待预算不以100 ms为统一分界；执行阶段HTTP取消与提交阶段的不确定性按[执行与调度](../执行与调度.md)处理，不能将取消等同未提交。本模块不再维护另一套任务状态机。

定义模块提供注册/编辑草稿、读取当前定义、检查依赖及清单、变更影响分析能力；调用与任务查询由 Execution 的公共接口提供。新增运行器不应修改 Data 查询模块，新增计算函数不应修改通用 API 入口中的类型分支。

## 5. 当前定义、实现更新与依赖

Function、Action 及输入输出引用的 Schema/Enum 均按稳定 ID 解析当前定义，不维护版本发布集。运行时和依赖软件版本仍作为环境信息保存，制品用内容摘要定位。每次更新替换当前函数定义，检查所有 Action 引用、订阅、周期规则及参数约束。

排队任务启动时取最新定义并重新校验，已开始任务和重试沿用本次记录的执行内容；不兼容变更先排空相关运行任务，不能用旧任务上下文绕过 Data 当前规则。改变输入单位、必填参数、返回类型、默认值行为或副作用时检查调用方。缓存结果是否成立取决于输入、当前实现及数据状态、外部依赖和确定性，不能默认所有 Function 都可缓存；定义变化后不得命中旧实现的缓存。共同流程见 [发布与迁移](../发布与迁移.md)。

## 6. 验收与待定事项

下面的定义契约检查同时适用于 Action；为避免重复维护，仅在此定义编号，Action 文档补充业务效果检查。

| 编号 | 要求 | 验收方法 |
| --- | --- | --- |
| CORE-06 | Action/Function 维护当前输入输出及执行要求，并声明副作用 | 无业务 version，引用仅含 ID；任务可追溯实际执行内容及制品摘要，排队与运行任务遵循统一更新规则；新增语言可接入 |
| CORE-07 | Function与Action分别维护源码编辑区，提供Python高亮与参数补全 | 独立源码按所属定义保存；补全使用当前中文参数，外部内容更新、禁用、撤销及窄屏可用；草稿不替换当前运行代码，绑定Action仍沿用被引用Function |
| CORE-08 | Python编写、诊断与草稿试运行闭环 | 语法错误可标记定位，格式化保留注释与语义，稳定ID改名提示旧引用；测试样例随草稿保存，试运行明确绑定已保存ETag；当前代码不受草稿试运行影响，过期草稿、撤权及迟到响应不会交付旧结果 |
| CORE-09 | JavaScript与Go源码、调试及实际执行接入 | 三语言分别使用对应高亮、补全、模板及真实源码工具；当前态、草稿和绑定Action按实际语言执行；中文键和精确值无损，缺镜像、编译失败、超时、撤权及语言切换均明确处理，保留Python兼容 |

还需验证正确输入/输出、单位不匹配、依赖缺失、运行器版本不支持、超时、资源超限及重复调用。执行公共验收使用 RUN-01～05。

待定：第三方依赖构建与分发、自定义容器/外部服务协议、运行器数据读取与联网能力、不可信代码生产隔离、大结果制品及保留方式。当前三语言纯计算及正式事务写入的范围以上文为准，分项验证统一见项目总览。
