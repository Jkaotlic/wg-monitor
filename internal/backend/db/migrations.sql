CREATE TABLE IF NOT EXISTS users (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    nickname TEXT UNIQUE NOT NULL,
    token_hash TEXT NOT NULL,
    expected_exit_ip TEXT NOT NULL,
    awg_iface TEXT NOT NULL,
    telegram_thread_id INTEGER,
    telegram_chat_id INTEGER,
    telegram_user_id INTEGER,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_seen_at TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_users_token_hash ON users(token_hash);
-- Agent bearer tokens must identify exactly one router. The non-unique lookup
-- index above is kept for older DBs; this unique index enforces the auth
-- invariant on every fresh or migrated database.
CREATE UNIQUE INDEX IF NOT EXISTS uq_users_token_hash ON users(token_hash);
-- Used by callbacks router on every TG forum-topic message routing
-- (GetByThreadID). Without it the lookup is a full table scan per
-- inbound message.
CREATE INDEX IF NOT EXISTS idx_users_thread_id ON users(telegram_thread_id) WHERE telegram_thread_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id INTEGER NOT NULL,
    check_name TEXT NOT NULL,
    status TEXT NOT NULL,
    details_json TEXT,
    ts TIMESTAMP NOT NULL,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_events_user_ts ON events(user_id, ts DESC);
-- retention.PruneBefore and event aggregations across all users.
CREATE INDEX IF NOT EXISTS idx_events_ts ON events(ts);

CREATE TABLE IF NOT EXISTS repair_intents (
    user_id       INTEGER  NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    check_name    TEXT     NOT NULL,
    hard_since    DATETIME NOT NULL,
    report_at     DATETIME NOT NULL,
    expires_at    DATETIME NOT NULL,
    lease_until   DATETIME,
    agent_version TEXT NOT NULL,
    tunnel_name   TEXT NOT NULL,
    PRIMARY KEY (user_id, check_name)
);

CREATE TABLE IF NOT EXISTS incident_state (
    user_id INTEGER NOT NULL,
    check_name TEXT NOT NULL,
    consecutive_fails INTEGER NOT NULL DEFAULT 0,
    consecutive_oks INTEGER NOT NULL DEFAULT 0,
    current_status TEXT NOT NULL DEFAULT 'ok',
    hard_since TIMESTAMP,
    last_alert_msg_id INTEGER,
    last_alert_at TIMESTAMP,
    silenced_until TIMESTAMP,
    acked_until TIMESTAMP,
    PRIMARY KEY (user_id, check_name),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);
-- StaleHards / AllActiveHard / ActiveHardForUserStatus все фильтруют
-- current_status='hard'. Без индекса каждый realert tick (раз в TickEverySec,
-- по умолчанию каждые 60s), ручной статус и каждый клик в Fleet-Health делают full scan.
CREATE INDEX IF NOT EXISTS idx_incident_state_hard ON incident_state(user_id, check_name) WHERE current_status = 'hard';

CREATE TABLE IF NOT EXISTS daily_soft_flaps (
    user_id INTEGER NOT NULL,
    check_name TEXT NOT NULL,
    flap_count INTEGER NOT NULL DEFAULT 0,
    date TEXT NOT NULL,
    PRIMARY KEY (user_id, check_name, date),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);
-- retention prunes daily_soft_flaps by date alongside events; PK doesn't
-- prefix on date so a date-range delete would be a full scan (DB-08).
CREATE INDEX IF NOT EXISTS idx_daily_soft_flaps_date ON daily_soft_flaps(date);

CREATE TABLE IF NOT EXISTS tg_state (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS router_operators (
    user_id          INTEGER NOT NULL,
    telegram_user_id INTEGER NOT NULL,
    granted_by       INTEGER NOT NULL,
    granted_at       TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, telegram_user_id),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);
-- HasAccess fires on every callback to a router-scoped action; needs an
-- index on the lookup pair. Composite PK already gives the right key order
-- (user_id, telegram_user_id) so no extra index needed.

-- tunnel_config_origin -- чем поднят туннель: провайдер, вариант (страна или
-- сервер) и когда конфиг выпущен. Без этой связи система не может ответить на
-- вопрос «каким конфигом сейчас живёт маршрутизация»: при импорте до сих пор
-- сохранялось только имя туннеля.
--
-- Заполняет мастер замены конфига. У туннелей, заведённых раньше или руками,
-- строки нет вовсе -- и экран честно говорит «происхождение неизвестно»,
-- вместо того чтобы выдумывать провайдера.
CREATE TABLE IF NOT EXISTS tunnel_config_origin (
    user_id     INTEGER NOT NULL,
    tunnel_id   TEXT NOT NULL,
    tunnel_name TEXT NOT NULL DEFAULT '',
    provider    TEXT NOT NULL,
    variant     TEXT NOT NULL DEFAULT '',
    issued_at   TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    issued_by   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, tunnel_id),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- Настройки починки на роутер. Отдельной таблицей, а не колонкой в users:
-- в проекте применяются только CREATE TABLE IF NOT EXISTS, ALTER TABLE не
-- используется ни разу, и заводить эту механику ради одного флага не стоит.
CREATE TABLE IF NOT EXISTS router_repair_settings (
    user_id     INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    auto_repair INTEGER NOT NULL DEFAULT 1,
    updated_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- tunnel_repair_settings -- автопочинка на VPN-туннель (v0.54). Строки нет --
-- выключено: включение только явное, с предупреждением на экране. Пустой
-- provider -- урезанный режим: только перезапуск.
CREATE TABLE IF NOT EXISTS tunnel_repair_settings (
    user_id        INTEGER NOT NULL,
    tunnel_id      TEXT    NOT NULL,
    -- tunnel_name -- имя VPN-туннеля при включении: id awg-manager
    -- переиспользует, и другое имя под тем же id -- уже чужой туннель.
    tunnel_name    TEXT    NOT NULL DEFAULT '',
    enabled        INTEGER NOT NULL DEFAULT 0,
    provider       TEXT    NOT NULL DEFAULT '',
    option         TEXT    NOT NULL DEFAULT '',
    allow_relocate INTEGER NOT NULL DEFAULT 0,
    policy_json    TEXT    NOT NULL DEFAULT '',
    -- relocate_spent -- страна «Amnezia Premium», которую автопочинка уже
    -- выпустила при смене локации (место в подписке): одна на настройку
    -- навсегда, повторное включение её не снимает. Пусто -- не выпускала.
    relocate_spent TEXT    NOT NULL DEFAULT '',
    updated_by     INTEGER NOT NULL DEFAULT 0,
    updated_at     TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, tunnel_id),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- tunnel_origin_unconfirmed -- конфиг на роутере не подтверждён проверкой
-- (v0.55): автопочинка положила в VPN-туннель другую локацию, а проверку она
-- не прошла. Происхождение всё равно указывает на неё -- на роутере теперь её
-- конфиг; строка здесь говорит «не подтверждена». Подтверждённая запись
-- происхождения строку удаляет. variant -- к какому варианту относится
-- отметка: происхождение могли перезаписать другим путём.
CREATE TABLE IF NOT EXISTS tunnel_origin_unconfirmed (
    user_id    INTEGER NOT NULL,
    tunnel_id  TEXT    NOT NULL,
    variant    TEXT    NOT NULL DEFAULT '',
    marked_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, tunnel_id),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- Заглушённые уведомления: пара «человек + роутер». Отдельной таблицей, а не
-- колонкой: выключатель личный, у одного роутера может быть несколько
-- получателей с разными решениями. Строка есть -- заглушено; строки нет --
-- уведомления идут. Дефолт «получает» держится отсутствием строки, поэтому
-- переносить данные при выкатке не нужно.
CREATE TABLE IF NOT EXISTS router_notify_mutes (
    telegram_user_id INTEGER   NOT NULL,
    user_id          INTEGER   NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    muted_at         TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (telegram_user_id, user_id)
);

-- Кому бот не смог доставить в личку. Telegram отвечает 403, пока человек сам
-- не заговорил с ботом, и починить это может только он. Пока уведомления шли
-- в группу, такого состояния не существовало: тема принимала всех. После
-- переезда недоставленность обязана быть видимой, иначе тревога исчезает
-- молча.
CREATE TABLE IF NOT EXISTS telegram_unreachable (
    telegram_user_id INTEGER   PRIMARY KEY,
    last_error       TEXT      NOT NULL,
    updated_at       TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Кому какое сообщение о поломке ушло. До переезда в личку адрес был один
-- (тема группы), и хватало единственного state.last_alert_msg_id: на него
-- отвечало «восстановилось» и в него дописывал статус мини-апп. Получателей
-- стало несколько, и один id перестал что-либо значить.
CREATE TABLE IF NOT EXISTS alert_messages (
    user_id          INTEGER   NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    check_name       TEXT      NOT NULL,
    telegram_user_id INTEGER   NOT NULL,
    message_id       INTEGER   NOT NULL,
    sent_at          TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, check_name, telegram_user_id)
);

-- Ответ на тревогу, который не дошёл ни одному получателю (Telegram лежал):
-- «восстановилось» и подобные. Автомат тревог к этому времени уже в ok, и
-- повторить сообщение некому, кроме обхода напоминаний (realert), который
-- шлёт его ответом на исходную тревогу и стирает строку. Одна строка на
-- проверку: новое «должен» заменяет старое (BOT-01, v0.61).
CREATE TABLE IF NOT EXISTS owed_replies (
    user_id    INTEGER   NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    check_name TEXT      NOT NULL,
    text       TEXT      NOT NULL,
    created_at TIMESTAMP NOT NULL,
    PRIMARY KEY (user_id, check_name)
);

-- Снимок версий на роутер: что стоит сейчас и что стояло до этого. Сказать
-- «вышло обновление» по одному отчёту нельзя -- отчёт приносит только «стало»,
-- а «было» не помнил никто: версии жили в кэше на пользователя, умиравшем с
-- рестартом бэкенда (callbacks/maint_audit_cache.go). Отсюда и таблица.
--
-- Одна строка на роутер. Пустая строка означает «поле в этом источнике не
-- приезжает»: version_audit знает HydraRoute Neo, обычный отчёт -- нет, и
-- смешивать их надо дополнением, а не перезаписью пустым. NULL там, где
-- значимо отсутствие (kmod_loaded, hrneo_installed): «агент не сказал» -- это
-- не «не загружено».
--
-- Читается точечно по роутеру: в горячие events за этим лезть не надо вовсе.
CREATE TABLE IF NOT EXISTS router_versions (
    user_id             INTEGER   PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    awgmgr_version      TEXT      NOT NULL DEFAULT '',
    awgmgr_backend      TEXT      NOT NULL DEFAULT '',   -- native/kernel: от него зависит смысл модуля ядра
    hrneo_version       TEXT      NOT NULL DEFAULT '',
    hrneo_installed     INTEGER,                          -- NULL = агент не сказал
    firmware_current    TEXT      NOT NULL DEFAULT '',
    firmware_avail      TEXT      NOT NULL DEFAULT '',
    firmware_channel    TEXT      NOT NULL DEFAULT '',
    keenetic_os         TEXT      NOT NULL DEFAULT '',
    kmod_version        TEXT      NOT NULL DEFAULT '',
    kmod_model          TEXT      NOT NULL DEFAULT '',
    kmod_loaded         INTEGER,                          -- NULL = старый агент не сообщает
    kmod_loaded_version TEXT      NOT NULL DEFAULT '',    -- загруженная в ядро версия модуля; расходится с kmod_version -- нужна перезагрузка
    prev_awgmgr_version TEXT      NOT NULL DEFAULT '',    -- «было» для предупреждения о перезагрузке
    prev_kmod_version   TEXT      NOT NULL DEFAULT '',
    changed_at          TIMESTAMP,                        -- когда версия панели или модуля менялась
    source              TEXT      NOT NULL,               -- 'report' | 'version_audit'
    updated_at          TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Грант на вход в веб-управление: ссылка, по которой дашборд открывается без
-- ручного токена. Это вход в систему, поэтому в базе лежит только sha256
-- случайного значения -- ровно как у users.token_hash; само значение уходит
-- человеку один раз и больше нигде не хранится.
--
-- Почему таблица, а не подпись: подпись без состояния не даёт трёх вещей
-- сразу -- срока, ТОЧЕЧНОГО отзыва (удалить одну строку) и лимита живых
-- грантов. Отдельный секрет подписи поэтому не заводится вовсе.
--
-- Ссылка МНОГОРАЗОВАЯ до истечения срока (решение оператора): условия
-- used_at IS NULL здесь нет как класса, и два одновременных предъявления --
-- это два успеха, а не один. Роль снятой одноразовости взяли на себя журнал
-- КАЖДОГО обмена (last_used_*, use_count), лимит живых грантов и точечный
-- отзыв.
--
-- telegram_user_id -- кому выдана. При обмене он сверяется с админом из
-- конфига, поэтому смена админа гасит все ссылки прежнего разом.
CREATE TABLE IF NOT EXISTS web_links (
    token_hash       TEXT      PRIMARY KEY,        -- sha256(hex) случайного значения
    telegram_user_id INTEGER   NOT NULL,           -- кому выдана; redeem сверяет с админом из конфига
    created_at       TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at       TIMESTAMP NOT NULL,           -- created_at + 12 часов
    last_used_at     TIMESTAMP,                    -- NULL = ещё не предъявляли
    last_used_remote TEXT,                         -- remote последнего предъявления, для журнала
    use_count        INTEGER   NOT NULL DEFAULT 0  -- ссылка многоразовая: сколько раз обменяли
);
CREATE INDEX IF NOT EXISTS idx_web_links_user ON web_links(telegram_user_id, expires_at);

-- Состояние новости об обновлении на экранах. Новость -- не тревога: у «вышла
-- новая версия» нет потока ok/fail, и псевдо-инцидент в incident_state всплыл
-- бы в списке тревог мини-аппа и в счётчике дашборда, то есть обновление
-- выглядело бы поломкой. Отсюда своя таблица.
--
-- Ключ включает version: правило «одна новость на выпуск» держится схемой, а
-- не кодом -- о той же версии второй строки не будет, а новая версия покажет
-- себя сама. dismissed_at скрывает новость об ЭТОЙ версии, а не про компонент
-- навсегда.
--
-- В личку из этой таблицы не уходит ничего: решение оператора 12.09.2026 --
-- про обновления говорят только экраны, личка остаётся каналом поломок.
CREATE TABLE IF NOT EXISTS router_update_reminders (
    user_id       INTEGER   NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    component     TEXT      NOT NULL,   -- 'awgmgr' | 'hrneo' | 'firmware' | 'kmod_reboot' | 'agent'
    version       TEXT      NOT NULL,   -- версия, о которой речь; для 'kmod_reboot' -- версия модуля
    first_seen_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    shown_at      TIMESTAMP,            -- когда экран впервые показал
    snoozed_until TIMESTAMP,            -- «отложить»
    dismissed_at  TIMESTAMP,            -- «скрыть»
    notified_at   TIMESTAMP,            -- v0.57: мягкое напоминание разослано
    PRIMARY KEY (user_id, component, version)
);
CREATE INDEX IF NOT EXISTS idx_update_reminders_user ON router_update_reminders(user_id);

-- Оживление агента (цикл 2б). Одна строка на роутер: намерение переустановить
-- агента, когда роутер снова появится. Секретов здесь нет ни байта -- таблицу
-- читают экраны. Статус меняется только условными переходами, поэтому
-- уведомление о закрытии уходит один раз.
CREATE TABLE IF NOT EXISTS revive_intents (
    user_id          INTEGER   PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    target_version   TEXT      NOT NULL DEFAULT '',   -- пусто = версия бэкенда на момент запуска
    status           TEXT      NOT NULL CHECK (status IN ('waiting','running','done','failed','cancelled','expired')),
    created_at       TIMESTAMP NOT NULL,
    updated_at       TIMESTAMP NOT NULL,
    expires_at       TIMESTAMP NOT NULL,
    attempts         INTEGER   NOT NULL DEFAULT 0,    -- засчитывается в момент запуска
    last_error       TEXT      NOT NULL DEFAULT '',   -- русский текст для экрана, без секретов
    last_probe_at    TIMESTAMP,
    last_probe_state TEXT      NOT NULL DEFAULT '',   -- offline|reachable|auth_error|tls_error|dns_error
    reachable_since  TIMESTAMP,
    reachable_probes INTEGER   NOT NULL DEFAULT 0,    -- сколько опросов подряд панель отвечает
    requested_by     INTEGER   NOT NULL DEFAULT 0,    -- Telegram-номер поставившего
    -- generation (Fix round 2, мандатное ревью): растёт на каждый Put/replace.
    -- Каждая запись, меняющая или трогающая строку, которую воркер прочитал
    -- РАНЬШЕ (RecordProbe, MarkRunning, BackToWaiting(+NoAttempt), Finish),
    -- обязана нести "AND generation = ?" с поколением из своего Get -- иначе
    -- Schedule, успевший переставить намерение в щель между чтением и записью
    -- воркера, был бы закрыт или переписан под чужим, устаревшим снимком
    -- (структурная защита вместо защиты только временем удержания замка).
    generation       INTEGER   NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_revive_intents_status ON revive_intents(status);

-- Секрет оживления: AES-256-GCM от JSON с паролями, AAD = user_id. Ключ лежит
-- в файле revive.key_file, а не в базе: утёкшая база без ключа не
-- расшифровывается. В ночной архив ключ не кладётся (includeReviveKey=false),
-- его хранят отдельно от бэкапов. Строка стирается при done|failed|cancelled|expired.
CREATE TABLE IF NOT EXISTS revive_secrets (
    user_id    INTEGER PRIMARY KEY REFERENCES revive_intents(user_id) ON DELETE CASCADE,
    nonce      BLOB    NOT NULL,
    ciphertext BLOB    NOT NULL
);

-- Сохранённые учётные данные роутера для авто-оживления (v0.45, решение
-- оператора 18.09: пароль root хранится зашифрованным). Тот же ключ и тот же
-- AES-256-GCM, что у revive_secrets (AAD = user_id); ключ -- в файле
-- revive.key_file, не в базе. В отличие от revive_secrets строка живёт до
-- «Забыть пароль», удаления роутера или отказа входа именно с этим паролем.
-- Наружу -- только факт «сохранён» (router_credentials.user_id).
CREATE TABLE IF NOT EXISTS router_credentials (
    user_id    INTEGER   PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    nonce      BLOB      NOT NULL,
    ciphertext BLOB      NOT NULL,
    saved_at   TIMESTAMP NOT NULL
);

-- v0.47: факты роутера (адрес выхода, линии, хуки, списки прошивки, журнал
-- пингчека). Одна строка на роутер и вид; блок заменяется целиком --
-- удалённый VPN-туннель уходит сам. Время -- текст фиксированной ширины
-- (db.FactTSLayout), чтобы сравнение строк было сравнением времени.
CREATE TABLE IF NOT EXISTS router_facts (
    user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind        TEXT    NOT NULL,
    body        TEXT    NOT NULL,
    at          TEXT    NOT NULL,
    received_at TEXT    NOT NULL,
    PRIMARY KEY (user_id, kind)
);

-- v0.47: серии неудач пингчека awg-manager. Строка на серию, не на пробу:
-- проб ~1900 в сутки на VPN-туннель, серий -- единицы.
CREATE TABLE IF NOT EXISTS awgm_ping_runs (
    user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    tunnel_id   TEXT    NOT NULL,
    tunnel_name TEXT    NOT NULL DEFAULT '',
    from_ts     TEXT    NOT NULL,
    to_ts       TEXT    NOT NULL,
    fails       INTEGER NOT NULL,
    went_down   INTEGER NOT NULL DEFAULT 0,
    recovered   INTEGER NOT NULL DEFAULT 0,
    error       TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (user_id, tunnel_id, from_ts)
);
CREATE INDEX IF NOT EXISTS idx_awgm_ping_runs_user_to ON awgm_ping_runs(user_id, to_ts);
CREATE INDEX IF NOT EXISTS idx_awgm_ping_runs_to ON awgm_ping_runs(to_ts);

-- v0.58: справочник людей Telegram -- имя и @ник по номеру, чтобы админ
-- выдавал доступ выбором из списка, а не вводом голого номера. Пополняется
-- при входе в мини-апп (initData), из личных сообщений боту и дотягиванием
-- getChat для владельцев и операторов без имени. Время -- текст
-- фиксированной ширины (db.FactTSLayout): сравнение строк = сравнение
-- времени. last_seen_at NULL -- человека не видели (имя дотянуто getChat).
-- name_checked_at -- последняя попытка getChat: повтор не чаще раза в сутки.
CREATE TABLE IF NOT EXISTS telegram_people (
    telegram_user_id INTEGER PRIMARY KEY,
    first_name       TEXT NOT NULL DEFAULT '',
    last_name        TEXT NOT NULL DEFAULT '',
    username         TEXT NOT NULL DEFAULT '',
    first_seen_at    TEXT NOT NULL,
    last_seen_at     TEXT,
    source           TEXT NOT NULL DEFAULT '',
    name_checked_at  TEXT
);

-- v0.59: журнал сторожа зависаний awg-manager. Агент шлёт журнал целиком,
-- пока он не изменится; первичный ключ -- дедупликация: вставка, которая
-- легла (ON CONFLICT DO NOTHING вернул 1 строку), и есть «новое событие».
-- Время -- текст фиксированной ширины (db.FactTSLayout).
CREATE TABLE IF NOT EXISTS awgm_unstick_events (
    user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    event_id    TEXT    NOT NULL,
    tunnel_id   TEXT    NOT NULL,
    tunnel_name TEXT    NOT NULL DEFAULT '',
    from_status TEXT    NOT NULL,
    steps       TEXT    NOT NULL DEFAULT '',
    result      TEXT    NOT NULL,
    to_status   TEXT    NOT NULL DEFAULT '',
    error       TEXT    NOT NULL DEFAULT '',
    at          TEXT    NOT NULL,
    PRIMARY KEY (user_id, event_id)
);
CREATE INDEX IF NOT EXISTS idx_awgm_unstick_events_at ON awgm_unstick_events(at);

-- Append-only operator activity. A row is inserted before a mutation and may
-- receive its terminal fields exactly once; it is never rewritten into a new
-- meaning. Summaries are redacted by the service before insertion.
CREATE TABLE IF NOT EXISTS operation_journal (
    seq         INTEGER PRIMARY KEY AUTOINCREMENT,
    operation_id TEXT    NOT NULL UNIQUE,
    request_id   TEXT    NOT NULL DEFAULT '',
    router_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    actor_id     INTEGER NOT NULL DEFAULT 0,
    action       TEXT    NOT NULL,
    source       TEXT    NOT NULL,
    started_at   TIMESTAMP NOT NULL,
    finished_at  TIMESTAMP,
    outcome      TEXT    NOT NULL DEFAULT '',
    reason_code  TEXT    NOT NULL DEFAULT '',
    summary      TEXT    NOT NULL DEFAULT '',
    command_id   TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_operation_journal_router_seq ON operation_journal(router_id, seq DESC);
CREATE INDEX IF NOT EXISTS idx_operation_journal_command ON operation_journal(command_id) WHERE command_id <> '';

CREATE TABLE IF NOT EXISTS notification_deliveries (
    event_key  TEXT    NOT NULL,
    router_id  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    chat_id    INTEGER NOT NULL,
    payload    BLOB    NOT NULL,
    status     TEXT    NOT NULL,
    generation INTEGER NOT NULL DEFAULT 0,
    revision   INTEGER NOT NULL DEFAULT 1,
    attempts   INTEGER NOT NULL DEFAULT 0,
    next_at    INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    PRIMARY KEY (event_key, chat_id)
);
CREATE INDEX IF NOT EXISTS idx_notification_due ON notification_deliveries(next_at)
    WHERE status IN ('pending','editing','sending');
CREATE INDEX IF NOT EXISTS idx_notification_expiry ON notification_deliveries(expires_at);

CREATE TABLE IF NOT EXISTS rollout_jobs (
    id                  TEXT PRIMARY KEY,
    target_version      TEXT NOT NULL,
    state               TEXT NOT NULL CHECK (state IN ('planned','canary_pending','observing','paused','rolling','complete','failed','cancelled')),
    created_by          INTEGER NOT NULL DEFAULT 0,
    created_at          TIMESTAMP NOT NULL,
    updated_at          TIMESTAMP NOT NULL,
    observation_started_at TIMESTAMP,
    pause_reason        TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_rollout_one_active ON rollout_jobs((1))
    WHERE state NOT IN ('complete','failed','cancelled');

CREATE TABLE IF NOT EXISTS rollout_targets (
    job_id       TEXT NOT NULL REFERENCES rollout_jobs(id) ON DELETE CASCADE,
    router_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    ordinal      INTEGER NOT NULL,
    role         TEXT NOT NULL CHECK (role IN ('canary','fleet')),
    status       TEXT NOT NULL DEFAULT 'planned' CHECK (status IN ('planned','queued','observed','failed','skipped')),
    command_id   TEXT NOT NULL DEFAULT '',
    queued_at    TIMESTAMP,
    observed_at  TIMESTAMP,
    PRIMARY KEY (job_id, router_id),
    UNIQUE (job_id, ordinal)
);
CREATE INDEX IF NOT EXISTS idx_rollout_targets_job_ordinal ON rollout_targets(job_id, ordinal);

-- Compact current-snapshot mirror of events (1 row per active (user_id, check_name)).
-- The backfill migration installs trg_events_latest_ai in the same transaction
-- that populates this snapshot. The trigger limits dashboard/status/tunnel reads
-- to O(checks per router) instead of scanning the full events history.
CREATE TABLE IF NOT EXISTS latest_events (
    user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    check_name   TEXT NOT NULL,
    event_id     INTEGER NOT NULL DEFAULT 0,
    status       TEXT NOT NULL,
    details_json TEXT NOT NULL DEFAULT '',
    ts           TEXT NOT NULL,
    PRIMARY KEY (user_id, check_name)
);
CREATE INDEX IF NOT EXISTS idx_latest_events_user_ts ON latest_events(user_id, ts DESC);

-- Persistent safe DNS setup jobs for sleeping/offline routers. Dispatched on
-- wake-up only after the router reaches min_agent_version and no conflicting
-- update/DNS action is active.
CREATE TABLE IF NOT EXISTS pending_dns_jobs (
    user_id            INTEGER   PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    engine             TEXT      NOT NULL,
    dry_run            INTEGER   NOT NULL DEFAULT 0,
    min_agent_version  TEXT      NOT NULL DEFAULT 'v0.74.3',
    status             TEXT      NOT NULL DEFAULT 'pending',
    attempts           INTEGER   NOT NULL DEFAULT 0,
    max_attempts       INTEGER   NOT NULL DEFAULT 3,
    created_at         TIMESTAMP NOT NULL,
    expires_at         TIMESTAMP NOT NULL,
    last_dispatched_at TIMESTAMP,
    last_cmd_id        TEXT      NOT NULL DEFAULT '',
    last_result_status TEXT      NOT NULL DEFAULT '',
    last_result_output TEXT      NOT NULL DEFAULT '',
    finished_at        TIMESTAMP
);
