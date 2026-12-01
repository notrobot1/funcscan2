# extractors/gn

Экстрактор GN (Generate Ninja) build-файлов для funcscan2.

Обрабатывает `BUILD.gn` и `*.gni` — файлы системы сборки Google, используемой в Chromium, V8, OpenHarmony/OHOS и их форках.

---

## Что извлекается

### Узлы

| Тип | Label | Пример |
|-----|-------|--------|
| Файл | `BUILD.gn` / `config.gni` | корневой узел файла |
| Таргет | имя таргета | `rs_probe`, `base`, `net_ssl` |

Каждый таргет несёт metadata:

```json
{
  "language":    "gn",
  "target_type": "ohos_executable",
  "kind":        "executable"
}
```

`kind` — нормализованный тип: `executable`, `static_library`, `shared_library`, `source_set`, `group`, `action`, `component`, `template`, `prebuilt`, `test`, `target` (для неизвестных кастомных шаблонов).

### Рёбра

| relation | Источник → Цель | Когда |
|----------|----------------|-------|
| `contains` | файл → таргет | каждый задекларированный таргет |
| `depends_on` | таргет → таргет | `deps`, `public_deps`, `data_deps`, `external_deps` |
| `imports_from` | файл → `.gni` файл | `import("//path/to/file.gni")` |

Все рёбра — `confidence: "EXTRACTED"`.

---

## Форматы зависимостей

GN поддерживает четыре вида ссылок на таргеты:

### `:local` — таргет в том же BUILD.gn

```gn
group("all") {
  deps = [ ":net_ssl", ":net_util" ]  # → resolves locally
}
```

Forward references поддерживаются: если таргет определён ниже по файлу — ссылка всё равно резолвится корректно.

### `//path/to:name` — абсолютная ссылка

```gn
deps = [ "//base:base", "//net:net_ssl" ]
```

Создаёт sourceless stub с ID равным тому, который сгенерирует `BUILD.gn` из указанной директории для таргета `name`. При обработке того файла stub rewire-pass заменяет stub реальным нодом.

```
app/BUILD.gn           base/BUILD.gn
  "app" ──depends_on──▶ [stub "base"] ──rewire──▶ "base" (real)
```

### `//path/to` — директория (имя таргета = последний сегмент пути)

```gn
deps = [ "//base" ]   # → эквивалентно "//base:base"
```

### `component:lib` — внешний компонент (без `//`)

Используется в OpenHarmony/OHOS для зависимостей между подсистемами:

```gn
external_deps = [
  "graphic_2d:librender_service_client",
  "hilog:libhilog",
]
```

Создаёт bare-name stub по имени lib-части (`libhilog`, `librender_service_client`). Если этот компонент встречается в корпусе — stub rewire-pass свяжет их автоматически.

---

## Поддерживаемые типы таргетов

Любой идентификатор вида `name("target") { }` распознаётся как таргет. Встроенные типы:

| GN / OHOS | kind |
|-----------|------|
| `executable`, `ohos_executable` | `executable` |
| `static_library`, `ohos_static_library` | `static_library` |
| `shared_library`, `ohos_shared_library` | `shared_library` |
| `source_set`, `ohos_source_set` | `source_set` |
| `group`, `ohos_group` | `group` |
| `action`, `action_foreach` | `action` |
| `copy` | `copy` |
| `component` | `component` |
| `test` | `test` |
| `template` | `template` |
| `ohos_prebuilt_etc`, `ohos_prebuilt_shared_library`, … | `prebuilt` |
| любой другой шаблон | `target` |

---

## Связь с кодом (CrossLanguage)

Флаг `CrossLanguage: true` означает, что GN-таргеты видны из любого языка через механизм вызовов. На практике это позволяет:

- Markdown документации (`[[BUILD.gn]]`, `` `rs_probe` ``) ссылаться на конкретные таргеты
- Инструментам анализа строить цепочки: C++ исходник → `source_set` таргет → `executable` → `group`

---

## Механизм cross-file разрешения

```
net/BUILD.gn                    base/BUILD.gn
  static_library("net_util")      static_library("base")
  shared_library("net_ssl") {       sources = [...]
    deps = [                      }
      ":net_util",        ←─ same-file: resolved immediately
      "//base:base",      ←─ cross-file: stub → rewire
    ]
  }
```

Stub ID для `//base:base` вычисляется как:

```
MakeID("base/BUILD", "base")  =  "base_build_base"
```

Реальный нод в `base/BUILD.gn` после `remapIDs()` получает тот же ID → stub rewire-pass объединяет их.

---

## Ограничения

- **Условные блоки** (`if (is_linux) { deps += [...] }`) — зависимости внутри `if`/`else` извлекаются из обеих веток, без учёта условия. Это может давать зависимости которые реально не присутствуют в конкретной конфигурации.
- **Вычисляемые имена** (`${target_name}`) — не поддерживаются; таргеты с переменной в имени пропускаются.
- **`foreach`** — не раскрывается; зависимости внутри `foreach` не извлекаются.
- **`sources`** — файлы исходников из `sources = [...]` не становятся отдельными нодами или рёбрами (только таргеты).
- **`.gni` содержимое** — `template` определения в `.gni` файлах извлекаются как обычные таргеты; вызовы этих шаблонов из других файлов также становятся таргетами с `kind: "target"`.

---

## Пример графа

Для файловой структуры:

```
base/BUILD.gn   → static_library("base"), source_set("test_support")
net/BUILD.gn    → static_library("net_util"), shared_library("net_ssl")
app/BUILD.gn    → executable("app"), group("app_helpers")
```

С зависимостями:

```
net_ssl    → depends_on → net_util        (":net_util")
net_ssl    → depends_on → base            ("//base:base")
app        → depends_on → base            ("//base:base")
app        → depends_on → net_ssl         ("//net:net_ssl")
app        → depends_on → app_helpers     (":app_helpers")
app_helpers→ depends_on → test_support    ("//base:test_support")
```

---

## Соответствие оригиналу

GN-экстрактор написан с нуля — graphify не обрабатывает GN файлы. Дизайн следует тем же принципам что и `extractors/sql`:

- Нет зависимости от tree-sitter — чистый regex + подсчёт скобок
- Sourceless stubs для cross-file refs → общий stub rewire-pass
- `CrossLanguage: true` для связи с кодовыми нодами
