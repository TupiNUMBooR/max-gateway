<!-- README.md -->

# MAX Gateway

![MAX Gateway](docs/banner.avif)

![Latest Release](https://img.shields.io/github/v/release/TupiNUMBooR/max-gateway)
![Release Date](https://img.shields.io/github/release-date/TupiNUMBooR/max-gateway)
![Build](https://img.shields.io/github/actions/workflow/status/TupiNUMBooR/max-gateway/release.yml?label=build&logo=githubactions)

![Top Lang](https://img.shields.io/github/languages/top/TupiNUMBooR/max-gateway?logo=go)
![License](https://img.shields.io/github/license/TupiNUMBooR/max-gateway)

[GitHub](https://github.com/TupiNUMBooR/max-gateway) | [GHCR](https://github.com/users/TupiNUMBooR/packages/container/package/max-gateway) | [Спецификация API](docs/messenger-gateway.md)

MAX Gateway подключает ваше приложение к боту в MAX. Через шлюз можно отправлять сообщения, файлы и кнопки. Входящие сообщения и нажатия кнопок шлюз передаёт вашему приложению HTTP-запросами. Токен бота хранится в шлюзе, а очередь входящих событий — в SQLite.

```mermaid
sequenceDiagram
    participant M as MAX
    participant G as MAX Gateway
    participant A as Приложение
    M-->>G: Пользователь пишет боту
    G->>G: Сохранить событие в SQLite
    G->>A: POST /v1/events/messenger
    A-->>G: 204 после сохранения
    A->>G: POST /v1/messages
    G->>M: Отправить ответ в чат
    M-->>G: ID сообщения
    G-->>A: 201 и message_ids
```

## Использование

Понадобятся [Docker и Docker Compose](https://docs.docker.com/get-docker/), токен бота MAX и приложение, которое принимает события шлюза.

### Настройка

Добавьте шлюз в `compose.yml` рядом с приложением. В примере сервис приложения называется `app` и слушает порт `8080`.

```yaml
# compose.yml
services:
  max-gateway:
    image: ghcr.io/tupinumboor/max-gateway:latest
    restart: unless-stopped
    env_file:
      - .env
    environment:
      GATEWAY_ID: max-main
      MESSENGER_CALLBACK_URL: http://app:8080/v1/events/messenger
      CALLBACK_RETENTION: "168h"
      SEND_RETENTION: "24h"
    volumes:
      - ./data:/data
```

Рядом создайте `.env`:

```dotenv
# .env
MAX_BOT_TOKEN=your-max-bot-token
DEBUG_LOGS=false
```

| Переменная | Что указать |
| --- | --- |
| `MAX_BOT_TOKEN` | Токен вашего бота в MAX. |
| `GATEWAY_ID` | Уникальное имя экземпляра шлюза, например `max-main`. Сохраняйте его при перезапусках. |
| `MESSENGER_CALLBACK_URL` | Полный URL, на который шлюз будет отправлять входящие события. |
| `MAX_DOWNLOAD_FILE_MIB` | Лимит скачивания одного вложения из MAX в МиБ, от 1 до 63. По умолчанию 20. |
| `CALLBACK_RETENTION` | Срок хранения завершённых колбэков. По умолчанию `168h` (7 дней). |
| `SEND_RETENTION` | Срок хранения результата отправки по ключу. По умолчанию `24h`, это же минимальное значение. |
| `DEBUG_LOGS` | Установите `true`, если нужны подробные логи. |

Запустите шлюз:

```sh
docker compose up -d max-gateway
```

Compose подключит оба сервиса к общей сети проекта. Из контейнера приложения обращайтесь к `http://max-gateway:8080`.

API работает без авторизации. Оставьте его доступным только в сети приложения. Сохраняйте каталог `./data` при обновлениях и выделяйте каждому экземпляру шлюза свой каталог данных.

### Особенности MAX

- Один экземпляр шлюза на токен бота. Шлюз использует long polling. Для того же бота нельзя одновременно подключить вебхук или второй poller. MAX рекомендует вебхуки для production. [Документация MAX](https://dev.max.ru/docs-api/methods/GET/updates/)
- В запросе на отправку через `/v1/messages` шлюз принимает до 20 МиБ на файл и 64 МиБ на весь запрос. Лимит на количество вложений вместе с клавиатурой — 12. Аудио и обычные файлы отправляются по одному. [Документация MAX](https://dev.max.ru/docs-api/objects/NewMessageBody)
- При `text_format: "markdown"` шлюз преобразует Markdown в HTML для MAX. Поддерживаются заголовки, выделение, цитаты, ссылки и код. Списки и таблицы отображаются строками, изображения из Markdown — ссылками, исходный HTML — текстом. [Форматирование в MAX](https://dev.max.ru/docs-api/use-cases/sending-messages/text-formatting)
- При отправке шлюз делит текст на части до **3500 символов**, включая разметку. Он предпочитает разрывы между абзацами, строками или словами. Вложения и `reply_to` идут с первой частью, кнопки — с последней. При правке шлюз возвращает `400 invalid_request`, если текст после преобразования превышает **4000 символов**. [Лимит текста в MAX](https://dev.max.ru/docs-api/objects/NewMessageBody)
- `seen` использует действие `mark_seen` из прежнего транспорта Шуры. Если MAX отклоняет это действие как неподдерживаемое, шлюз возвращает `501 unsupported`.
- Для подключения к тестовому серверу можно задать `MAX_API_URL`. По умолчанию используется `https://platform-api2.max.ru`.

### Локальная проверка колбэков

Корневой `compose.yml` рассчитан на разработку. Он публикует API на `127.0.0.1:8081` и отправляет события тестовому приёмнику на хосте через `host.docker.internal:8082`. В примере для приложения выше шлюз отправляет события напрямую сервису `app` в Docker-сети.

Из корня репозитория запустите `python3 tools/test-max-callback.py`, чтобы слушать события от шлюза. Для проверки отправки через работающий шлюз выполните `python3 tools/test-max-callback.py --send`. Скрипт читает адрес приёмника из конфигурации Compose и продолжает слушать события до Ctrl+C.

## API

| Метод и путь | Что делает |
| --- | --- |
| `POST /v1/messages` | Отправляет сообщение с текстом, файлами или кнопками. |
| `PATCH /v1/chats/{chat_id}/messages/{message_id}` | Меняет текст, подпись или кнопки сообщения. |
| `DELETE /v1/chats/{chat_id}/messages/{message_id}` | Удаляет сообщение. |
| `POST /v1/chats/{chat_id}/typing` | Показывает, что бот печатает. |
| `POST /v1/chats/{chat_id}/seen` | Отмечает весь чат прочитанным. |
| `POST /v1/interactions/{interaction_id}/answer` | Подтверждает нажатие кнопки и при необходимости показывает короткое уведомление. |

### Отправка сообщения

Напишите боту в MAX и возьмите `chat_id` из полученного события. Затем выполните из контейнера приложения с установленным `curl`:

```sh
curl -fsS http://max-gateway:8080/v1/messages \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: hello-42' \
  -d '{"chat_id":"chat-42","text":"Привет из MAX Gateway!"}'
```

Замените `chat-42` на фактический ID чата. При успешной отправке шлюз вернёт `201`:

```json
{"message_ids":["msg-102"]}
```

Для каждой новой отправки задавайте новый `Idempotency-Key`. Если ответ потерялся, повторите запрос с тем же ключом и тем же содержимым.

С файлами используйте `multipart/form-data`. Часть `message` содержит JSON, остальные части — файлы. Для ответа на сообщение укажите его ID в `reply_to`. Кнопка `link` открывает ссылку, а кнопка `action` присылает вашему приложению событие о нажатии.

Длинный текст шлюз делит по абзацам, переносам строк или словам. Если границы нет, делит по символам Unicode. Файлы и `reply_to` идут с первой частью, кнопки — с последней. Успешный ответ содержит ID всех частей по порядку.

### Входящие события

Шлюз отправляет по одному событию на `MESSENGER_CALLBACK_URL`. Например:

```json
{
  "type": "message_received",
  "gateway_id": "max-main",
  "event_id": "event-891",
  "chat_id": "chat-42",
  "user_id": "user-17",
  "message_id": "msg-101",
  "text": "Привет!"
}
```

События с файлами приходят в multipart. Часть `event` содержит JSON, остальные — скачанные вложения. Ваше приложение должно вернуть `204 No Content`, когда сохранило событие и переданные файлы. Для защиты от дублей используйте пару `(gateway_id, event_id)` и отвечайте `204` также на повторы уже сохранённого события.

Нажатие кнопки приходит как `button_pressed` с `payload` и `interaction_id`. Чтобы показать пользователю короткое уведомление, передайте этот `interaction_id` в ручку `answer`. HTTP-ответ `204` на сам колбэк подтверждает получение события.

### Ошибки

Ориентируйтесь на `error.code`. Например, при `attachment_too_large` и `delivery: "not_sent"` приложение может отправить только текст с новым ключом. Если исход `unknown`, сообщение могло дойти, поэтому автоматическая отправка текста может дать дубль.

Схемы запросов, форматы вложений и таблица кодов ошибок описаны в [Messenger Gateway API v1](docs/messenger-gateway.md).

## Гарантии доставки

- Очередь входящих событий и результаты отправки сохраняются между перезапусками при сохранении каталога данных.
- Колбэки доставляются в порядке приёма внутри каждого чата. Разные чаты могут обрабатываться одновременно. При сетевом сбое, `429` или `5xx` шлюз повторяет колбэк с тем же `event_id`.
- Повтор отправки с тем же ключом и содержимым возвращает сохранённый результат или `409 request_in_progress`, пока запрос выполняется.
- При сбое отправки длинного сообщения шлюз возвращает подтверждённые ID в `error.message_ids`. Даже после перезапуска повтор с тем же ключом возвращает сохранённый исход и не повторяет отправку.
- После перезапуска каждый чат может сразу продолжить доставку с первого ожидающего колбэка. Задержка повторов хранится в памяти.
- При очистке удаляются завершённые колбэки и результаты отправок, у которых истёк срок хранения.

- На одно вложение отводится до двух минут с учётом повторов. Попытка прерывается после 15 секунд ожидания заголовков или 15 секунд без данных при скачивании.
