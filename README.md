# registry-backend

The server that backs ComfyUI Registry, a public collection of custom node packs used in ComfyUI. Read the [docs]() to publish your first node. Browse existing nodes at https://registry.comfy.org.

The backend API server for [Comfy Registry](https://registry.comfy.org) and [Comfy CI/CD](https://ci.comfy.org).

[Discord](https://discord.gg/comfyorg)

[Registry Frontend](https://github.com/Comfy-Org/registry-web)

[cli](https://github.com/Comfy-Org/comfy-cli)

## 第一阶段：用私有 Registry 安装节点包

Registry 的 API 和 ZIP 存储可以使用不同域名。将 `NODE_PACK_BASE_URL` 设置为制品根地址。VPS 自托管时该地址为 `REGISTRY_EXTERNAL_URL` 加上 `/artifacts`，签名 PUT 由 Registry 后端接收。上游 GCS 模式仍使用 GCS 签名 PUT。发布者需要该 Registry 的发布者 ID 和发布令牌。

1. **构建。** 在与 ComfyUI 目标镜像的系统、架构及原生库兼容的构建环境中，先编译需要的原生扩展，再把它与 Python 入口、`pyproject.toml` 放在同一待发布目录。使用 Python 3.11+ 执行 `python3 scripts/node_pack.py build <待发布目录> --out <输出目录>`，会生成版本化 ZIP 以及 `.zip.sha256`。包应能使用宿主 PyTorch 和包内依赖直接运行。将原节点 `install.py` 中必要的构建步骤提前到构建环境完成。
2. **发布。** 从密钥管理系统提供环境变量 `COMFY_REGISTRY_TOKEN`，执行 `python3 scripts/node_pack.py publish <节点.zip> --registry https://registry.example.com`。先向 Registry 登记版本，再向签名地址上传该 ZIP。自托管后端校验结构、解压大小及 `pyproject.toml` 中的节点名、版本、发布者，校验通过后才保存原包并开放该版本的安装查询。Registry 的签名 PUT 和制品 HEAD 响应头 `X-Checksum-Sha256` 提供服务端计算的摘要。核对下载摘要后，将版本和摘要交给镜像构建。
3. **安装。** 在配套 ComfyUI 仓库的 Docker 构建中设置 `COMFY_REGISTRY_URL` 为私有 API 根地址，`COMFY_NODE_PACKS` 为以空格分隔的 `包名@版本#ZIP的SHA256`。镜像内的 Manager 会执行 `comfy node install`，核对摘要并跳过节点依赖安装。ComfyUI 启动后按原机制扫描 `custom_nodes/`。此阶段在镜像构建时完成安装。

自托管后台删除整个节点包时会下架该包并保留版本历史和 ZIP。管理员或原发布者可使用同一包名重新发布，包会在 ZIP 校验通过后恢复。恢复已有版本时上传与原制品 SHA-256 一致的 ZIP。内容有改动时使用新版本号。

### 发布节点类型和 Schema

在目标镜像加载待发布的节点包后，从受信任的 ComfyUI `/object_info` 采集该包的节点类型。每个 `--node-id` 都填注册 ID，也就是 API 工作流中的 `class_type`。采集前确认快照中的内容适合公开展示，例如模型选择列表。使用 `--object-info-file` 可以从已保存的快照采集。

```sh
python3 scripts/node_pack.py manifest --comfy-url http://127.0.0.1:8188 \
  --node-id RegistryCRC32C --out /path/to/staging/comfy-nodes.json
python3 scripts/node_pack.py build /path/to/staging --out /tmp/node-packs
```

在隔离、断网且没有其他自定义节点包的目标 ComfyUI 镜像中，验收最终 ZIP。验收器用实际 ComfyUI 加载器注册节点，对比清单 ID 的完整集合和输入输出 Schema。未注册、漏声明、重复注册或 Schema 不一致都会使验收失败。模型或资源导出的动态选项需要在验收时显式声明可变化的输入。

```sh
python3 scripts/verify_node_pack_runtime.py /path/to/final.zip \
  --comfy-root /app/ComfyUI --device default --require-manifest --result-out /path/to/verified.json
```

上传同一个 ZIP 后，在持有 `REGISTRY_NODE_VERIFIER_KEY` 的受信任签名环境提交报告。签名环境与节点执行环境分开，验收器运行时无需密钥。Registry 校验签名并重新计算发布制品的 SHA-256。通过后，版本详情和 `GET /nodes/{nodeId}/versions/{version}/comfy-nodes` 才会展示对应节点。只有验证通过的版本进入节点 ID 搜索。

```sh
python3 scripts/submit_node_verification.py /path/to/verified.json \
  --registry https://registry.example.com
```

补录旧版本时，从私库下载该版本的原 ZIP，在目标镜像执行相同验收，去掉 `--require-manifest`。验收器从实际注册结果生成报告，签名提交过程只写节点索引，原 ZIP 和版本号照旧。

验收进程超时或报错时不会生成成功报告。使用新的报告输出路径重跑，并在退出码为零后提交。Registry 读取已发布 ZIP 超时会返回 `504`，可以重试原报告。只有核验完成后才会开启短事务写入索引。

公开目录的搜索框可以直接输入节点 ID。自动化客户端可把 API 工作流中的 `class_type` 原样传给 `GET /comfy-nodes/resolve`，返回所有匹配包和各包最新的匹配版本。这个查询只匹配已公开、已建立索引的可安装版本。安装时使用命中的 `node_id@version`，因为包的最新发布版可能已经移除了该节点。

**可运行的 Rust 示例。** [CRC-32C 节点](examples/crc32c) 通过 Python 标准库加载包内原生库。安装 Rust 和 Python 3.11+ 后，以下命令会编译本机架构的库、检查已知输入、生成 ZIP 和摘要。在自己的 Registry 发布示例前，先将 `examples/crc32c/node/pyproject.toml` 中的发布者和源码地址改为实际值。

```sh
sh examples/crc32c/build.sh /tmp/node-packs
python3 scripts/node_pack.py publish /tmp/node-packs/example-crc32c-1.0.0.zip \
  --registry https://registry.example.com
```

将 `RegistryCRC32C` 的输入设为 `123456789`，输出接到 `PreviewAny`，结果应为 `e3069283`。当前镜像的一组锁定版本对应一个目标平台；不同平台的原生制品需要独立发布版本。

### 在 VPS 上运行私库

`docker-compose.vps.yml` 启动 Registry 和 PostgreSQL，用独立的命名卷保存节点 ZIP 和数据库。首次启动会建立数据库表。默认监听 `127.0.0.1:18082`，可在 VPS 上直接访问，也可通过 SSH 转发。

自托管上传限制为 ZIP 512 MiB、解压后 2 GiB、20,000 个条目及 256 KiB 的 `pyproject.toml`。校验失败可修正后重试同一版本。签名地址过期后，使用同一发布者凭据重新登记待上传版本获取新地址。

在 VPS 的仓库目录中，首次部署生成 `.env` 并启动服务。`.env` 中的密码和签名密钥要随部署持久保管。

```sh
umask 077
if [ ! -e .env ]; then
  printf 'REGISTRY_DB_PASSWORD=%s\nREGISTRY_JWT_SECRET=%s\n' \
    "$(openssl rand -hex 32)" "$(openssl rand -hex 32)" > .env
fi
docker compose -f docker-compose.vps.yml up --build -d --wait
curl -fsS http://127.0.0.1:18082/health
```

从客户端建立 SSH 隧道时，两端使用同一个端口，使私库返回的制品地址也能通过隧道访问。

```sh
ssh -N -L 18082:127.0.0.1:18082 vps
```

通过 HTTPS 域名访问时，将反向代理指向 Registry 的回环端口，并在 `.env` 设置 `REGISTRY_EXTERNAL_URL=https://registry.example.com`。该地址应同时代理 Registry API 和 `/artifacts/`，`COMFY_REGISTRY_URL` 使用同一域名。若改用另一个回环端口，可设置 `REGISTRY_HTTP_PORT`。

在 VPS 上用 `docker compose -f docker-compose.vps.yml exec -T registry /go/bin/app bootstrap-publisher <发布者ID>` 生成发布凭据。发布端从密钥管理系统将凭据传给 `COMFY_REGISTRY_TOKEN`，节点包中 `PublisherId` 填对应发布者 ID。

自托管网页管理默认关闭。需要启用时，在后端 `.env` 中设置 `REGISTRY_ADMIN_PASSWORD`（8 至 72 字节），或用 `openssl rand -hex 32` 生成 `REGISTRY_ADMIN_KEY`。两个变量只能设置其中一个。重新创建 Registry 容器后，打开私库网页的管理入口，使用设置的密码或密钥登录。网页和 Registry API 需由同一个 HTTPS 地址提供，回环地址可以使用 HTTP。管理会话保存在服务进程内，重启后需要重新登录。原有脚本继续使用独立的发布者凭据。

网页下架包或版本会停止通过 Registry 安装接口分发它，同时保留版本历史和之前生成的 ZIP。已有制品直链仍可读取保留的 ZIP。

### 在 VPS 上使用 Amazon S3 存储节点 ZIP

在现有 `.env` 中按 [.env.example](.env.example) 添加 `AWS_NODE_PACK_BUCKET` 和 `AWS_REGION`，分别填入专用于此 Registry 的私有 S3 桶名称和桶所在区域。保留部署现有的 `REGISTRY_DB_PASSWORD` 和 `REGISTRY_JWT_SECRET`。使用访问密钥时，在 VPS 的 `.env` 填入 `AWS_ACCESS_KEY_ID` 和 `AWS_SECRET_ACCESS_KEY`。如果使用临时凭据，同时填入 `AWS_SESSION_TOKEN`。将 VPS 的 `.env` 权限设为 `600`。Registry 也支持 AWS SDK 默认凭据链加载的角色凭据。S3 桶保持启用阻止公开访问。AWS 身份需要该桶的 `s3:ListBucket` 权限，以及该桶对象的 `s3:GetObject` 和 `s3:PutObject` 权限。详见 [AWS SDK 凭据配置](https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/configure-gosdk.html)和 [S3 HeadObject 权限](https://docs.aws.amazon.com/AmazonS3/latest/API/API_HeadObject.html)。

使用源码部署时，执行 `docker compose -f docker-compose.vps.yml up --build -d --wait`。使用预构建镜像时，先准备新版后端镜像和 Compose 文件，将 `REGISTRY_IMAGE` 指向新版镜像，再执行 `docker compose -f docker-compose.vps.yml up -d --no-build --no-deps registry`。

ZIP 经 Registry 校验并保存在私有 S3 桶后开放安装，同时尝试写入本地热缓存。下载先读原有本地制品和热缓存，只有本地未命中才访问 S3。S3 临时不可用时，本地命中的 ZIP 仍可下载。已有 S3 制品在首次成功下载和校验后进入热缓存。未命中的 HEAD 请求只查询 S3 元数据。

热缓存默认使用持久化的 `node-backups` 卷。在 VPS 的 `.env` 设置 `REGISTRY_LOCAL_BACKUP_PATH=/mnt/registry-backups` 可改用已有磁盘上的可写目录。容量由 `NODE_PACK_CACHE_MAX_GIB` 设置，填写 GiB 正整数，默认 `10`。上限统计已缓存的 ZIP 和校验文件。缓存满时清理最久未访问的副本，S3 上的制品和原有 `node-artifacts` 卷继续保存。超过缓存上限的单个 ZIP 直接通过 S3 交付。

自定义 Compose 或直接运行后端时，可用 `NODE_PACK_MIRROR_DIR` 指定单独的缓存目录。留空时使用 `NODE_PACK_STORAGE_DIR/.s3-cache`。上传暂存文件需要额外磁盘空间。

## Local Development

### Golang

Install Golang [here](https://go.dev/doc/install).

Install go packages

`go get`

### Atlas

Atlas is used for editing the database, so install it from <https://github.com/ariga/atlas/?tab=readme-ov-file#quick-installation>

### Supabase

Install [Supabase Cli](https://supabase.com/docs/guides/cli/getting-started)

`brew install supabase/tap/supabase`

`supabase start`

Open [Supabase Studio](http://127.0.0.1:54323/project/default) locally.

### Set up local ADC credentials

Install GCloud CLI <https://cloud.google.com/sdk/docs/install>

These are needed for authenticating Firebase JWT token auth + calling other GCP APIs.

When testing login with registry, use this:
`gcloud config set project dreamboothy-dev`

`gcloud auth application-default login`

If you are testing creating a node, you need to impersonate a service account because it requires signing cloud storage urls.

`gcloud auth application-default login --impersonate-service-account 357148958219-compute@developer.gserviceaccount.com`

TODO(robinhuang): Create a service account suitable for dev.

### Start API Server

`docker compose up`

This commands starts the server with Air that listens to changes. It connects to the Supabase running locally.

# Code Generation

Make sure you install the golang packages locally.

`go get`

## Schema Change

Update the files in `ent/schema`.

### Regenerate code

This should search all directories and run go generate. This will run all the commands in the `generate.go` files in the repository.

`go generate ./...`

Or manually run:

`go run -mod=mod entgo.io/ent/cmd/ent generate --feature sql/upsert --feature sql/lock --feature sql/modifier ./ent/schema`

### Generate Migration Files

Run this command to generate migration files needed for staging/prod database schema changes:

```shell
atlas migrate diff migration --dir "file://ent/migrate/migrations" --to "ent://ent/schema" --dev-url "docker://postgres/15/test?search_path=public"
```

## API Spec Change (openapi.yml)

### Regenerate code

This should search all directories and run go generate. This will run all the commands in the `generate.go` files in the repository.

`go generate ./...`

Or manually run:

`export PATH="$PATH:$HOME/bin:$HOME/go/bin"`

<https://github.com/deepmap/oapi-codegen/issues/795>

`oapi-codegen --config drip/codegen.yaml openapi.yml`

## TroubleShooting / Common Errors

Here are some common errors and how to resolve them.

### Security Scan

If you are calling the `security-scan` endpoint, you need to add the endpoint url to `docker-compose.yml` and then make sure you have the correct permissions to call that function.

Check the `security-scan` Cloud Function repo for instructions on how to do that with `gcloud`.

For non Comfy-Org contributors, you can use your own hosted function or just avoid touching this part. We keep the security scan code private to avoid exploiters taking advantage of it.

### Firebase Token Errors

Usually in localdev, we use dreamboothy-dev Firebase project for authentication. This conflicts with our machine creation logic because all of those machine images are in dreamboothy. TODO(robinhuang): Figure out a solution for this. Either we replicate things in dreamboothy-dev, or we pass project information separately when creating machine images.

### Creating VM instance error

**Example:**

```
{
    "severity": "ERROR",
    "error": "error creating instance: Post \"https://compute.googleapis.com/compute/v1/projects/dreamboothy/zones/us-central1-a/instances\": oauth2: \"invalid_grant\" \"reauth related error (invalid_rapt)\" \"https://support.google.com/a/answer/9368756\"",
    "time": "2024-02-26T01:32:27Z",
    "message": "Error creating instance:"
}

{
    "severity": "ERROR",
    "error": "failed to get session using author id 'nz0vAxfqWLSrqPcUhspyuOEp03z2': error creating instance: Post \"https://compute.googleapis.com/compute/v1/projects/dreamboothy/zones/us-central1-a/instances\": oauth2: \"invalid_grant\" \"reauth related error (invalid_rapt)\" \"https://support.google.com/a/answer/9368756\"",
    "time": "2024-02-26T01:32:27Z",
    "message": "Error occurred Path: /workflows/:id, Method: GET\n"
}
```

**Resolution:**

You would likely need to run `gcloud auth application-default login` again and
restart your docker containers/services to pick up the new credentials.

### Calling CreateSession endpoint

Use the postman collection to call the CreateSession endpoint. You should be able to import changes with `openapi.yml`
file.
You should use this as a request body since there are list of supported GPU type.

```json
{
  "gpu-type": "nvidia-tesla-t4"
}
```

### Bypass Authentication Error

In order to bypass authentication error, you can add make the following changes in `firebase_auth.go` file.

```go
package drip_middleware

func FirebaseMiddleware(entClient *ent.Client) echo.MiddlewareFunc {
 return func(next echo.HandlerFunc) echo.HandlerFunc {
  return func(ctx echo.Context) error {
   userDetails := &UserDetails{
    ID:    "test-james-token-id",
    Email: "test-james-email@gmail.com",
    Name:  "James",
   }

   authdCtx := context.WithValue(ctx.Request().Context(), UserContextKey, userDetails)
   ctx.SetRequest(ctx.Request().WithContext(authdCtx))
   newUserError := db.UpsertUser(ctx.Request().Context(), entClient, userDetails.ID, userDetails.Email, userDetails.Name)
   if newUserError != nil {
    log.Ctx(ctx).Info().Ctx(ctx.Request().Context()).Err(newUserError).Msg("error User upserted successfully.")
   }
   return next(ctx)
  }
 }
}

```

### Machine Image Not Found

We use a custom machine image to create VM instances. That machine image is specified in `docker-compose.yml` file.

```yaml
MACHINE_IMAGE: "comfy-cloud-template-3"
```

If you are getting an error that the machine image is not found, you can create a new machine image by following the
steps below:

**TODO**: explore steps to create machine image with comfy setup.

For the purpose of just testing endpoints, you don't really need to worry about Comfy specific machine image.
You can simply create a new VM on the GCP console and use that VM's image to create a new machine image.
And then update the `docker-compose.yml` file with the new machine image name.

## Clean Up Resources

You can use this script to cleanup resources for specific user.

```shell
`docker compose -f scripts/cleanup/docker-compose.cleanup.yml run --rm cleanup -u <user id>`
```
