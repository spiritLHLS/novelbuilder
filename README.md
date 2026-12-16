# NovelBuilder

[English](README.en.md)

## 安装

安装 [Git](https://git-scm.com/downloads) 和 [Docker Compose](https://docs.docker.com/compose/install/)，启动 Docker。

```sh
git clone --recurse-submodules https://github.com/spiritLHLS/novelbuilder.git
cd novelbuilder
cp .env.example .env
```

在 `.env` 中将 `ADMIN_PASSWORD` 设为自己的强密码，然后启动服务。

```sh
docker compose -f docker-compose.minimal.yml up -d --build
```

打开 [http://127.0.0.1:8080](http://127.0.0.1:8080)，用 `admin` 和刚设置的密码登录。

首次登录后，清空 `.env` 中的 `ADMIN_PASSWORD` 并重新执行启动命令，避免以后重启时覆盖在页面里修改的密码。

## 使用

1. **配置模型**　进入「系统 → AI 模型配置 → 添加模型配置」，填写名称、服务地址、密钥和模型名，设为默认并保存。
2. **新建项目**　在「项目管理」点击「新建项目」。需要参考资料时，进入「参考书与导入」上传并完成分析。
3. **编写卷纲**　在「互动构思」设置章数，按「发散 → 推演 → 收束」整理思路，或直接手写。编辑手稿，核对后写入蓝图。
4. **生成章节**　在「蓝图规划」提交审核并批准，选择「仅生成本卷」。细纲完成后，在「章节生成」点击「生成新章节」。
5. **续写或导出**　回到「互动构思」追加下一卷。写最后一卷时勾选「这是终卷」。在「章节生成 → 导出」选择 TXT、Markdown、EPUB 或 JSON。

## 启用 HTTPS（可选）

将域名解析到服务器，开放 TCP 端口 80 和 443。在 `.env` 中修改以下两项，把 `write.example.com` 换成自己的域名。

```dotenv
NB_DOMAIN=write.example.com
ALLOWED_ORIGINS=https://write.example.com
```

```sh
docker compose -f docker-compose.minimal.yml -f docker-compose.reverse-proxy.yml up -d
```

用自己的 HTTPS 地址登录。需要使用本机模型时，按 [DeepSeek Harness 安装步骤](harness/deepseek/README.md) 操作。
