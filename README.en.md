# NovelBuilder

[简体中文](README.md)

## Install

Install [Git](https://git-scm.com/downloads) and [Docker Compose](https://docs.docker.com/compose/install/), then start Docker.

```sh
git clone --recurse-submodules https://github.com/spiritLHLS/novelbuilder.git
cd novelbuilder
cp .env.example .env
```

Set a strong `ADMIN_PASSWORD` in `.env`, then start the service.

```sh
docker compose -f docker-compose.minimal.yml up -d --build
```

Open [http://127.0.0.1:8080](http://127.0.0.1:8080) and sign in as `admin` with the password you set.

After the first sign-in, clear the value of `ADMIN_PASSWORD` in `.env` and run the start command again. This keeps future restarts from overwriting password changes made in the app.

## Use

1. **Set up a model.** Under System → AI Models, add a profile. Enter a profile name, service URL, API key and model name, set it as the default and save.
2. **Create a project.** Under Projects, select New Project. If using references, upload and analyze them under References.
3. **Outline a volume.** Open Story workshop and set the chapter count. Explore ideas, develop a direction and refine the outline, or write one yourself. Edit the draft and confirm it before saving it to the blueprint.
4. **Write chapters.** Submit and approve the blueprint, then generate outlines for the current volume only. Once ready, open Chapters and generate a new chapter.
5. **Continue or export.** Return to the workshop to add another volume. Mark the last one as final. Under Chapters → Export, choose TXT, Markdown, EPUB or JSON.

## Enable HTTPS (optional)

Point your domain to the server and open TCP ports 80 and 443. Edit these entries in `.env`, replacing `write.example.com` with your domain.

```dotenv
NB_DOMAIN=write.example.com
ALLOWED_ORIGINS=https://write.example.com
```

```sh
docker compose -f docker-compose.minimal.yml -f docker-compose.reverse-proxy.yml up -d
```

Sign in at your HTTPS address. To use a local model, follow the [DeepSeek Harness installation steps](harness/deepseek/native/README.md).
