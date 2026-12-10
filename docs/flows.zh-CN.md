# PVC 访问与文件操作

[English](flows.md) · [返回中文版 README](../README.zh-CN.md)

下面的图沿着一次请求说明真实网关如何处理文件。挂载选择描述的是 Kubernetes 模式；本地运行时网关连接预先配置的代理，界面演示模式则不经过网关。

[可编辑的流程图源码](diagrams/zh-CN)

<a name="data-flow"></a>

## 文件内容和目录元数据分别去哪儿

![文件内容和目录元数据分别去哪儿](diagrams/zh-CN/data-flow.png)

文件存放在卷上。网关内存还保存已确认的上传分片编号和任务进度。网关重启会丢失这些记录，但已写入卷的文件仍然保留。跨代理复制使用另一条数据路径，见[后台任务](#jobs)。

<a name="access"></a>

## 打开 PVC 并查看占用它的工作负载

![打开 PVC 并查看占用它的工作负载](diagrams/zh-CN/access.png)

卷策略只能收窄用户已有的权限。写操作还要求卷本身可写。查看使用方不会启动代理，也不会延长已有挂载的占用时间。[请求授权](../internal/gateway/server.go) · [使用方查询](../internal/gateway/consumers.go)

<a name="browse"></a>

## 浏览、搜索与刷新目录

![浏览、搜索与刷新目录](diagrams/zh-CN/browse.png)

索引未命中不代表目录为空。翻页时，有效游标直接读取已索引的目录，不会每翻一页就重新扫描。未绑定的卷不能扫描，浏览也不会触发绑定。[目录与搜索接口](../internal/gateway/files.go) · [索引查询](../internal/indexer/indexer.go)

<a name="mount"></a>

## 选择挂载与切换临时代理

![选择挂载与切换临时代理](diagrams/zh-CN/mount.png)

单节点卷可能需要先释放临时挂载，工作负载才能挂载。同一时刻只允许一个 Pod 使用的卷（`ReadWriteOncePod`）正被工作负载占用时，不复用其挂载。若旧代理仍可能接受请求，又无法确认它已停止接受旧代次请求，协调器不会发布新路由。[协调器](../internal/coordinator/coordinator.go) · [路由租约](../internal/coordinator/lease.go)

<a name="upload"></a>

## 上传文件与断点续传

![上传文件与断点续传](diagrams/zh-CN/upload.png)

续传时先查询原会话，只补缺失分片。提交前，文件字节已经写入卷内的 `.pvcgw-uploads/`。能装进单个分片的小文件可以用一次请求上传，无需创建会话。校验算法为 SHA-256。[会话与分片转发](../internal/gateway/upload.go) · [落盘与校验](../internal/agent/upload.go)

<a name="download"></a>

## 下载文件与路由切换续读

![下载文件与路由切换续读](diagrams/zh-CN/download.png)

浏览器接收的是一个下载响应。途中换路由时，网关可以从尚未发给浏览器的第一个字节重试；后续请求核对文件版本标识（ETag），避免拼接不同版本的内容。[下载签名与范围读取](../internal/gateway/download.go)

<a name="jobs"></a>

## 复制、移动与修改权限

![复制、移动与修改权限](diagrams/zh-CN/jobs.png)

复制需要源卷读权限，移动需要源卷写权限。跨代理移动按文件推进，整个目录不会作为一次原子操作完成。非递归权限修改直接返回；创建目录、重命名和删除也同步执行，代理成功后网关再更新索引。[后台任务与传输路由](../internal/gateway/jobs.go) · [同步文件操作](../internal/gateway/files.go)
