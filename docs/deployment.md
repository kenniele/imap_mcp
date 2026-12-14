# OAuth и деплой на VPS

Production перенесён на VPS 16 октября 2026: `deploy@148.135.208.115`,
каталог `/home/deploy/imap_mcp`, Compose `imap_mcp`, сеть `edge-imap`.
Домен остаётся `https://imap-mcp.chickenkiller.com/mcp`.
Proxy — самостоятельный проект `kenniele/server-infra`, контейнер
`server-infra-caddy-1`; каталог `/home/deploy/server-infra`.
Его конфигурация и deployment не зависят от приложений. БД PostgreSQL 17 не публикуется наружу.

## Деплой через API

До первого push в `main` нужно настроить сервис деплоя на VPS для проекта
`imap_mcp`, установить проверенные `deploy/release.sh` и `deploy/docker-compose.prod.yml`,
разрешить серверу чтение пакета GHCR, проверить локальный workflow
`deploy-application.yml` и задать переменную репозитория `DEPLOY_API_URL`.
При изменениях в скрипте или Compose обновляй доверенные файлы на сервере отдельно.

После проверок GitHub Actions публикует образ в GHCR и передаёт его digest
в `deploy-application.yml`. Общий workflow авторизуется через GitHub OIDC.
При недоступности API выкладка завершается ошибкой. Перехода на SSH нет.
Сервер выбирает локальный комплект файлов, сохраняет точную ссылку на образ
в `deploy/current/image.digest`,
проверяет локальный `/ready`, HTTPS через Caddy именно нового сервера и внешний
OAuth endpoint. Предыдущий bundle сохраняется в `deploy/previous`.
`MCP_POSTGRES_IMAGE` позволяет закрепить PostgreSQL по digest.

Перед миграцией скрипт проверяет Compose и локальную доступность образа из
`deploy/current/image.digest`, если уже есть успешный релиз. При сбое замены
`mail-mcp`, проверки `/ready` или HTTPS он запускает только прежний `mail-mcp`
по сохранённому digest, сверяет ID запущенного образа и повторяет те же проверки.
Если при замене скрипт получил SIGHUP, результат
отката записывается в `deploy/releases/<SHA>/rollback.log`. PostgreSQL при откате
не перезапускается, применённые миграции сохраняются. Новая схема должна
поддерживать предыдущую версию приложения. Несовместимые изменения нужно
разнести по отдельным релизам.

Даже после успешного отката job завершается ошибкой. При `Application rollback failed`
или `No previous release` проверь фактический образ и готовность сервиса вручную.
Ссылка `deploy/current` указывает на последний успешный релиз и при первом
неудачном развёртывании отсутствует.

Для ручного отката запусти workflow `rollback` из `main` в GitHub Actions.
Доверенный скрипт принимает `ROOT --rollback` и под блокировкой выбирает
`deploy/previous`. Он использует только локальные Compose и образ прежнего
релиза без загрузки, миграций и запуска старого скрипта. После успешных
проверок ссылки `current` и `previous` меняются местами. Повторный запуск
переключит версию обратно. При неудаче скрипт пытается вернуть текущий образ.

Команда для проверки текущего выпуска

```bash
root=/home/deploy/imap_mcp
export MCP_IMAGE=$(cat "$root/deploy/current/image.digest")
docker compose --project-name imap_mcp --project-directory "$root" \
  --env-file "$root/.env" -f "$root/deploy/current/docker-compose.prod.yml" ps
```

Старое приложение на `88.218.68.176` остановлено. Его Caddy временно
проксирует этот домен на новый сервер для клиентов со старым DNS.
Старую БД нельзя запускать как актуальную после выдачи новых OAuth tokens:
для обратного переноса нужен свежий дамп с активного сервера.

## Устаревший деплой по SSH до переноса

Команды ниже документируют прежний сервер. Не используйте их адреса,
пути и proxy network для текущего production; актуальные значения приведены выше.

Продакшен: `https://imap-mcp.chickenkiller.com/mcp`, проект
`kenniele/imap_mcp`, VPS `fitlog@88.218.68.176`, папка `/home/fitlog/imap_mcp`.
Это отдельный Compose-проект `imap_mcp` рядом с FitLog.

Как в FitLog, GitHub Actions проверяет Go, собирает образ в GHCR и выкладывает
его по SSH. На VPS Go не компилируется. Образ закреплён полным SHA коммита.
Перед заменой приложения выполняются `check-config` и `migrate`, после —
проверки базы, публичного OAuth discovery и защиты `/mcp`.
Общий `fitlog-caddy` управляется отдельно: workflow его не пересоздаёт.

## 1. Подготовить OAuth на VPS один раз

С локального компьютера, из репозитория, скопируй только помощник настройки:

```bash
scp deploy/configure-oauth.py fitlog@88.218.68.176:/home/fitlog/imap_mcp/configure-oauth.py
```

На VPS:

```bash
cd /home/fitlog/imap_mcp
python3 configure-oauth.py
```

Помощник создаёт закрытую резервную копию `.env` и два случайных OAuth-секрета.
Повторный запуск сохраняет эти секреты. `POSTGRES_PASSWORD`, `MCP_SECRET_KEY`,
`MCP_AUTH_TOKEN` и остальные настройки сохраняются.
Он записывает:

```dotenv
AUTH_MODE=oauth
MCP_PUBLIC_URL=https://imap-mcp.chickenkiller.com/mcp
MCP_OAUTH_CLIENT_ID=mail-mcp-chatgpt
MCP_OAUTH_CLIENT_SECRET=<отдельный случайный секрет клиента>
MCP_OAUTH_LOGIN_TOKEN=<отдельный случайный ключ входа владельца>
MCP_OAUTH_REDIRECT_URIS=https://chatgpt.com/connector_platform_oauth_redirect
MCP_PROXY_NETWORK=deployments_default
```

`OIDC_ISSUER` и `OIDC_ALLOWED_SUBJECT` для встроенного OAuth не нужны.
Пароли приложений Mail.ru/Яндекса/Gmail уже находятся в зашифрованной базе.
Ключ `MCP_SECRET_KEY` должен остаться прежним, иначе их нельзя будет расшифровать.

## 2. Обновить только блок IMAP в общем Caddyfile

На VPS сделай копию и открой реальный файл:

```bash
cp -p /home/fitlog/fitlog/deployments/Caddyfile \
  "/home/fitlog/fitlog/deployments/Caddyfile.bak.$(date +%Y%m%d-%H%M%S)"
nano /home/fitlog/fitlog/deployments/Caddyfile
```

В существующем блоке `imap-mcp.chickenkiller.com` замени строку `@public`:

```caddyfile
    @public path /mcp /oauth/mcp/* /.well-known/oauth-protected-resource /.well-known/oauth-protected-resource/mcp /.well-known/oauth-authorization-server
```

Остальные строки этого блока и домены FitLog/Event Connect сохраняются.
Не добавляй второй блок с тем же доменом. Применение:

```bash
docker exec fitlog-caddy caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile &&
docker exec fitlog-caddy caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile
```

## 3. Настроить GitHub Actions secrets

Выполняй на своём компьютере, где установлен `gh` и есть доступ к репозиторию.
Вместо нового ключа можно использовать уже настроенный ключ деплоя FitLog.
Показанные команды создают отдельный ключ для этого проекта.

```bash
gh auth login

ssh-keygen -t ed25519 -f "$HOME/.ssh/imap_mcp_deploy" -N '' -C imap-mcp-deploy

cat "$HOME/.ssh/imap_mcp_deploy.pub" | ssh fitlog@88.218.68.176 \
  'umask 077; mkdir -p ~/.ssh; cat >> ~/.ssh/authorized_keys'

ssh -i "$HOME/.ssh/imap_mcp_deploy" fitlog@88.218.68.176 true

gh secret set DEPLOY_HOST --repo kenniele/imap_mcp --body '88.218.68.176'
gh secret set DEPLOY_USER --repo kenniele/imap_mcp --body 'fitlog'
gh secret set DEPLOY_PORT --repo kenniele/imap_mcp --body '22'
gh secret set DEPLOY_SSH_KEY --repo kenniele/imap_mcp < "$HOME/.ssh/imap_mcp_deploy"

ssh-keygen -F 88.218.68.176 > /tmp/imap-mcp-known-hosts
test -s /tmp/imap-mcp-known-hosts &&
gh secret set DEPLOY_KNOWN_HOSTS --repo kenniele/imap_mcp < /tmp/imap-mcp-known-hosts

gh variable set DEPLOY_PATH --repo kenniele/imap_mcp --body '/home/fitlog/imap_mcp'
```

При первом SSH-подключении сверь fingerprint сервера с данными провайдера;
в Actions используется уже доверенный ключ хоста с `StrictHostKeyChecking=yes`.
Приватный SSH-ключ передаётся напрямую в GitHub secret и не выводится в терминал.
OAuth-секреты и пароли почты в GitHub не нужны: они остаются в `.env`/PostgreSQL на VPS.

Для приватного GHCR-пакета пользователь `fitlog` должен иметь доступ к образу.
Если Docker уже авторизован для FitLog с подходящими правами на новый пакет,
этого достаточно. Иначе на VPS:

```bash
docker login ghcr.io -u kenniele
```

В приглашении пароля введи GitHub token с правом `read:packages` и доступом
к пакету `imap_mcp`. Не записывай его в `.env` и не отправляй в чат.
`GITHUB_TOKEN` для сборки/публикации Actions предоставляет автоматически.

## 4. Выпустить версию

После попадания изменений в `main` запускается `test → build → deploy`.
Повторный запуск текущего `main`:

```bash
gh workflow run deploy.yml --repo kenniele/imap_mcp --ref main
gh run list --repo kenniele/imap_mcp --workflow deploy.yml --limit 5
gh run watch --repo kenniele/imap_mcp
```

Workflow доставляет только `docker-compose.prod.yml` и `release.sh` в
`deploy/releases/<SHA>`. `.env`, root override и исходники на VPS он не заменяет.
Продакшен запускается с отдельным самостоятельным compose-файлом; root override
в этом режиме не используется. Сети, alias и переменные OAuth уже включены в prod.
Используется прежний `imap_mcp_postgres_data`, поэтому аккаунты сохраняются.
Первый переход может пересоздать контейнер PostgreSQL из-за смены конфигурации
томов/alias; содержимое volume остаётся прежним.

Проверки после выкладки:

```bash
curl -i --max-time 15 https://imap-mcp.chickenkiller.com/mcp
# Ожидается 401 с WWW-Authenticate и resource_metadata.
curl -fsS https://imap-mcp.chickenkiller.com/.well-known/oauth-protected-resource/mcp
curl -fsS https://imap-mcp.chickenkiller.com/.well-known/oauth-authorization-server
curl -I --max-time 15 https://fitlog.chickenkiller.com
curl -I --max-time 15 https://event-connect.duckdns.org
```

Для CLI после такого деплоя используй prod-конфигурацию, чтобы обычный `up`
случайно не переключил приложение обратно на локальный образ:

```bash
cd /home/fitlog/imap_mcp
export MCP_IMAGE=$(docker inspect imap_mcp-mail-mcp-1 --format '{{.Config.Image}}')
docker compose --project-name imap_mcp --project-directory "$PWD" --env-file .env \
  -f deploy/current/docker-compose.prod.yml exec mail-mcp /mail-mcp account list
```

## 5. Подключить ChatGPT

Создай MCP-подключение с URL `https://imap-mcp.chickenkiller.com/mcp` и OAuth.
Для веб-версии укажи заранее зарегистрированные client credentials:

- Client ID: значение `MCP_OAUTH_CLIENT_ID`.
- Client secret: значение `MCP_OAUTH_CLIENT_SECRET`.

Сверь точный callback в интерфейсе с `MCP_OAUTH_REDIRECT_URIS`.
Сервер публикует RFC 9207 issuer identification и возвращает `iss` в редиректе,
поэтому стандартный callback — `https://chatgpt.com/connector_platform_oauth_redirect`.
Если интерфейс показывает другой адрес, добавь именно его в allowlist и
пересоздай только `mail-mcp` с прежним образом через prod compose.

Посмотреть значения можно только на своём VPS:

```bash
cd /home/fitlog/imap_mcp
grep '^MCP_OAUTH_' .env
```

После начала подключения откроется страница Mail MCP. В неё введи
`MCP_OAUTH_LOGIN_TOKEN` и разреши доступ. Этот ключ не является client secret
или паролем какого-либо почтового ящика. Не отправляй вывод `.env` в чат.
В настольном клиенте с DCR обычно достаточно URL и прохождения той же страницы.
DCR ограничена native loopback callback; веб-клиент использует заданные credentials.

Разрешён только `mail.read`; `offline_access` сохраняет подключение до 30 дней.
Access token действует час, refresh ротируется. Смена login/client secret или
списка callback отзывает прежние grants; для сохранения подключения не меняй их
при каждом деплое. Коды/токены хранятся только в виде SHA-256-хешей.

Официальные требования: [OAuth в ChatGPT MCP](https://developers.openai.com/plugins/build/auth).

## Диагностика IMAP

Обычный `LOG_LEVEL=info` выводит итог инструмента и каждого аккаунта. Для
частичных результатов итог содержит `result=partial` и `account_error_count`;
пустое поле `error` у инструмента не означает успех всех ящиков.

У ошибки аккаунта есть `error_stage`, `error_kind`, `imap_status`, `imap_code`,
`error_types` (типы внутренних ошибок без их текста) и `parser_area`
(фиксированная метка части ответа, например `envelope` или `body_structure`).
Например, `error_stage=examine`, `imap_status=NO`, `imap_code=NOPERM` означает
отказ при открытии папки для чтения. Неизвестные коды провайдера заменяются на
`OTHER`. Сырой текст ответа не сохраняется.

Для подробной диагностики установи `LOG_LEVEL=debug` в `.env` и пересоздай
только `mail-mcp` с текущим образом через production compose. Появятся начало
и завершение этапов `pool_acquire`, `decrypt_credentials`, `tls_connect`,
`greeting`, `login`, `list_folders`, `examine`, `uid_search`,
`uid_fetch_metadata`, `uid_fetch_section` и `mime_parse`. Все строки связаны `request_id`;
также выводятся alias аккаунта, инструмент, длительность, оставшийся бюджет
времени, повторное использование соединения и числовые параметры операции.
Пароли, токены, адреса отправителей, темы, запросы поиска, имена папок и
содержимое писем не логируются даже в debug.

```bash
docker logs --since=10m --tail=200 -f imap_mcp-mail-mcp-1
```

После диагностики можно вернуть `LOG_LEVEL=info` и пересоздать только
`mail-mcp`. Уровень логов читается при запуске процесса.

Для Mail.ru в проекте закреплена локальная копия `go-imap/v2` beta.8 с
узким исправлением разбора `BODYSTRUCTURE`: отсутствующие значения параметров
multipart могут приходить как `NIL`. Они пропускаются, остальные параметры,
структура текста и метаданные вложений сохраняются. Настройки ящика и пароль
приложения для этого менять не требуется. Подробности патча и его исходная
версия описаны в `third_party/go-imap/LOCAL_PATCHES.md`; каталог нужен и для
локальной сборки, и для Docker.

## Устаревший ручной откат на прежнем сервере

Бандлы прежних успешных версий сохраняются. Чтобы вернуться к проверенной версии,
выполни на VPS, подставив её полный SHA:

```bash
bash /home/fitlog/imap_mcp/deploy/releases/<FULL_SHA>/release.sh \
  /home/fitlog/imap_mcp ghcr.io/kenniele/imap_mcp:<FULL_SHA>
```

Откат приложения не откатывает базу. Workflow не запускает `down`,
`--remove-orphans`, удаление volumes или глобальную чистку Docker.
Успешные проверки деплоя подтверждают HTTP/OAuth discovery и связь с PostgreSQL;
вход в реальном ChatGPT и IMAP-доступ к каждому ящику проверяются отдельно.

## Ежедневные общие резервные копии

С 2026-10-18 production включён в общий backup Pulse + FitLog + IMAP + server-infra.
Таймер `server-backup.timer` пользователя deploy выполняется каждый день в
**04:00 Europe/Moscow** независимо от SSH-сеанса. Архивы age:
`/home/deploy/server-backups/archives`, хранение 14 дней; автоматическая загрузка
на Mac каждый час в `~/Backups/server-services/archives`, хранение 30 дней.
Mac забирает накопившиеся копии после включения/пробуждения, пока они есть на VPS.
Включены custom dump БД, `.env`, текущий release, ключи приложений и Caddy state.
Ключ расшифровки остаётся на Mac: `~/.ssh/server_backups.agekey`, не на VPS/Git.

Состояние: `systemctl --user list-timers server-backup.timer` и
`~/server-backups/last-success.json` / `last-error.json` на VPS;
`~/Backups/server-services/last-success.json` / `last-error.json` на Mac.
Первое восстановление всех трёх БД в отдельный PostgreSQL проверено 2026-10-18.
Исходники, тесты и полная инструкция восстановления — `server-infra/backups/README.md`.
Общий backup работает отдельно от релизов приложения; предыдущие разовые копии
сохраняются. Архив IMAP содержит данные сервиса, а не содержимое почтовых ящиков.
