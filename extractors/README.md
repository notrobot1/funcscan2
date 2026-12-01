# extractors

Пакет `extractors` превращает набор исходных файлов в единый граф кода.

Каждый файл разбирается экстрактором своего языка (подпакет, например `extractors/go`).
После этого запускаются кросс-файловые проходы: идентификаторы нормализуются, ссылки и вызовы связываются с объявлениями, каждый язык добавляет проходы по своим правилам.

---

## Быстрый старт

```go
files, _ := extractors.CollectFiles("path/to/repo")
result, err := extractors.Extract(files, extractors.Options{Root: "path/to/repo"})
// result.Nodes, result.Edges — граф
```

---

## Схема графа

### Узел (`Node`)

| Поле | Тип | Описание |
|------|-----|----------|
| `id` | string | Уникальный ID, например `src/foo_bar_baz` |
| `label` | string | Человекочитаемое имя (`Bar`, `baz()`) |
| `file_type` | string | Всегда `"code"` для AST-экстракции |
| `source_file` | string | Путь к файлу (относительно root) |
| `source_location` | string | `"L<строка>"`, например `"L42"` |
| `_callable` | bool | true для функций/методов |
| `_callable_class` | bool | true для типов/классов/интерфейсов |
| `metadata.arity` | int | Число параметров метода |
| `metadata.min_arity` | int | Минимальное число параметров (для variadic) |
| `metadata.variadic` | bool | true если последний параметр variadic |
| `metadata.kind` | string | `"interface"`, `"constructor"`, `"operator"` |
| `metadata.namespace` | string | Kotlin/Java пакет, C# namespace |
| `metadata.kotlin_object` | bool | true для Kotlin object singleton |

### Ребро (`Edge`)

| Поле | Тип | Описание |
|------|-----|----------|
| `source` / `target` | string | ID узлов |
| `relation` | string | Тип связи (см. ниже) |
| `confidence` | string | `"EXTRACTED"` или `"INFERRED"` |
| `confidence_score` | float64 | 0.0–1.0 (1.0=точно, 0.85=inferred, 0.75=слабо) |
| `source_file` | string | Файл где объявлена связь |
| `source_location` | string | `"L<строка>"` |
| `weight` | float64 | Всегда 1.0 |

### Типы рёбер

| relation | Значение |
|----------|----------|
| `contains` | файл/namespace → класс/функция |
| `method` | класс → метод |
| `calls` | функция → вызываемая функция |
| `imports` | файл → импортируемый модуль |
| `inherits` | класс → суперкласс |
| `implements` | класс → интерфейс |
| `dispatches_to` | интерфейс-метод → реализация |

---

## Поддерживаемые языки

### C (`.c`, `.h`)

**Экстрактор:** `extractors/c` (пакет `clang`)

- Узлы: файл, функция, struct/union (typedef), enum
- Рёбра: `contains`, `imports` (`#include`), `calls`, `references` (тип поля/параметра/return)
- Кросс-файловые проходы:
  - `resolveIncludeEdges` — разрешает bare-stem цели `#include "foo.h"` к реальным file node IDs (порт Python `_resolve_c_include_edges`)
  - `resolveMemberCalls` — `obj.field()` / `obj->method()` через struct field-type table

**Соответствие Python:** `extract_c`, `_import_c`, `_C_CONFIG`.

---

### C++ (`.cpp`, `.cc`, `.cxx`, `.hpp`, `.hh`, `.hxx`)

**Экстрактор:** `extractors/cpp`

- Узлы: файл, namespace, class/struct/union/enum, метод, функция
- Рёбра: `contains`, `method`, `inherits`, `imports`, `calls`, `references`
- Метаданные: `namespace`, `kind: "abstract"` для pure-virtual классов, `_ret`, `_cpp_qualified`, `_cpp_class`
- Кросс-файловые проходы:
  - `resolveIncludeEdges` — то же что для C
  - `attachOutOfLineMethods` — прикрепляет `Foo::bar()` определения к классу `Foo` через `method` ребро (порт Python `_attach_cpp_out_of_line_methods`)
  - `resolveMemberCalls` — 2-tier confidence:
    - **EXTRACTED (1.0):** `Foo::bar()` или `this->bar()` — тип указан явно
    - **INFERRED (0.85):** `obj.bar()` — тип из таблицы полей/параметров
    - Inheritance walk: `lookupMethod` рекурсивно по `inherits`

**Соответствие Python:** `extract_cpp`, `_CPP_CONFIG`, `_resolve_cpp_member_calls`, `_attach_cpp_out_of_line_methods`, `_resolve_c_include_edges`.

**Нормализация исходника перед парсингом (byte-length preserving):**
- `normalizeCLI` — C++/CLI (`ref class`, `gcnew`, `^`, `%`) → стандартный C++ (порт Python `_normalize_cpp_cli`)
- `normalizeExportMacros` — бланкует ALL_CAPS export macros (`class DLL_EXPORT Foo`) (порт Python `_normalize_cpp_export_macros`)
- `blankConditionalDirectives` — бланкует `#if`/`#elif`/`#else`/`#endif` директивы, сохраняя все ветки видимыми (упрощённый порт Python `_recover_cpp_conditional_initializers`)

**Дополнительные узлы:**
- `augmentStringTests` — `TEST_CASE("name")` / `SCENARIO("name")` doctest/Catch2 (порт Python `_augment_cpp_string_tests`)
- Enumerators: `enum class Color { Red, Green, Blue }` → `case_of` рёбра
- `using X = Y` type aliases → отдельные type узлы
- Header guard detection + `_cpp_include_proof` stamping

**Кросс-файловые проходы:**
- `resolveChainedCalls` — multi-hop receiver через `_ret` metadata

**Известные ограничения:**
- Нет шаблонных специализаций (`template<> class Foo<int>`)
- Нет разрешения `std::` стандартных типов (намеренно — не в корпусе)
- `blankConditionalDirectives` создаёт дубликаты когда обе ветки объявляют одинаковые методы (pipeline dedup устраняет)

---

### Go (`.go`)

**Экстрактор:** `extractors/go`

- Узлы: файл, пакет, функция, метод, тип (struct/interface/alias)
- Рёбра: `contains`, `method`, `imports`, `calls`, `inherits`
- Кросс-файловые проходы:
  - `mergeDeclarations` — сворачивает копии одного типа из нескольких файлов пакета
  - `resolveTypeReferences` — связывает `pkg.T` с объявлением через import path
  - `resolveMemberCalls` — `x.Method()` по receiver type table
  - `resolveInterfaceDispatch` — interface → implementations

**Confidence:** EXTRACTED для явно типизированных вызовов, INFERRED для выведенных.

---

### Java (`.java`)

**Экстрактор:** `extractors/java` · Family: `"jvm"` (общая с Kotlin)

- Узлы: файл, класс, интерфейс, enum, record, аннотация, метод, конструктор
- Рёбра: `contains`, `method`, `imports` (включая static imports), `inherits`, `implements`, `calls`
- Метаданные на методах: `arity`, `min_arity`, `variadic`
- Кросс-файловые проходы:
  - `resolveMemberCalls` — полный resolver с наследованием:
    - **EXTRACTED (1.0):** `this.m()`, `super.m()`, явно типизированный receiver
    - **INFERRED (0.85):** receiver выведен из таблицы полей/параметров
    - Overload resolution по arity (`_one`-эквивалент): при нескольких overloads выбирает тот, чьё число параметров совпадает с числом аргументов вызова; при амбигуитете — первый задекларированный
    - Inheritance walk: сначала цепочка классов ("class wins"), затем интерфейсы уровень за уровнем
  - `resolveInterfaceDispatch` — `implements` → `dispatches_to`

**Соответствие Python:** `_resolve_java_member_calls`, `_import_java`.

**Известные ограничения:**
- Нет разрешения chained receiver calls (`builder().size(3).build()`)
- Нет tracking return types для step-by-step typing
- `argc` для вызовов не записывается в RawCall (нет аргумент-каунта при разборе AST)

---

### C# (`.cs`)

**Экстрактор:** `extractors/csharp`

- Узлы: файл, namespace, класс, интерфейс, struct, enum, record, delegate, метод, конструктор, оператор
- Рёбра: `contains`, `method`, `imports` (using), `inherits`, `calls`
- Метаданные на методах: `arity`, `min_arity`, `variadic`, `kind` (`"constructor"`, `"operator"`)
- Предобработка исходника (до tree-sitter):
  - `blankPreprocessor` — бланкует `#if`/`#elif`/`#else`/`#endif` блоки, сохраняя line/column (порт Python `_blank_csharp_preprocessor`)
  - `escapeContextualNames` — экранирует `partial`/`required`/`async`/`nint`/`nuint`/`with` когда используются как идентификаторы
- Кросс-файловые проходы:
  - `resolveMemberCalls` — 4 уровня уверенности (порт Python `_resolve_csharp_member_calls`):
    - **EXTRACTED (1.0):** `this.M()` → enclosing class
    - **EXTRACTED (1.0):** `base.M()` → единственный resolvable base class
    - **EXTRACTED (1.0):** `Type.M()` (с заглавной буквы) → явно указанный тип
    - **INFERRED (0.75):** `recv.M()` → тип из таблицы полей/параметров
    - Inheritance walk с "poison" при unresolved base
  - `resolveConstructorCalls` — связывает `new X(...)` с перегрузкой конструктора (порт Python `_resolve_csharp_constructor_calls`)
  - `resolveInterfaceDispatch` — `inherits` interface → `dispatches_to`

**Соответствие Python:** `_resolve_csharp_member_calls`, `_resolve_csharp_constructor_calls`, `_blank_csharp_preprocessor`, `_escape_csharp_contextual_names`.

**Известные ограничения:**
- `var x = T.P` (member access, не вызов) не инферируется (только `new T()` и `R.M<A>()`)
- Нет field-chaining (`x.F.M()`) — только прямые chained calls через `_ret`
- Generic type substitution поддерживает только первый тип параметра `#0` при разрешении chained calls

---

### Kotlin (`.kt`, `.kts`)

**Экстрактор:** `extractors/kotlin` · Family: `"jvm"` (общая с Java)

- Узлы: файл, класс, interface, object singleton, функция, type alias
- Рёбра: `contains`, `method`, `imports`, `inherits`, `calls`
- Метаданные на методах: `arity`, `min_arity`, `variadic`
- Метаданные на классах: `kotlin_object: true` для object declarations, `namespace` для пакета
- Кросс-файловые проходы:
  - `resolveImportTargets` — перезаписывает цели import-рёбер с bare-name ID на реальный node ID через package-index (порт Python `_resolve_kotlin_import_targets`)
  - `resolveMemberCalls` — два вида receivers:
    - **Object/singleton call** (`kotlin_object_receiver`): **EXTRACTED (1.0)** — receiver называет тип явно
    - **Typed receiver**: **INFERRED (0.85)** — тип из таблицы полей/параметров
    - Overloads: при нескольких — первый задекларированный (Kotlin не различает перегрузки по типу)
  - `resolveInterfaceDispatch` — interface → implementations

**Соответствие Python:** `_resolve_kotlin_import_targets`, `_resolve_kotlin_member_calls`, `kotlin_dispatch.py`.

**Известные ограничения:**
- argc не записывается в RawCall при разборе AST (нет arity-based overload selection)
- Полный `CsharpNameResolver` со scope_chain не реализован (упрощённый variant — same-ns + using)

---

## Pipeline

```
files
  ↓ extractFiles()          параллельный AST-разбор (N воркеров)
  ↓ merge()                 собирает Nodes + Edges + RawCalls
  ↓ MergeDeclarations       Go: сворачивает типы одного пакета
  ↓ remapIDs()              делает IDs независимыми от checkout path
  ↓ disambiguateCollidingIDs()
  ↓ ResolveTypeReferences   Go: привязывает `pkg.T` к объявлению
  ↓ rewireUniqueStubs()     заменяет sourceless stubs реальными узлами
  ↓ resolveCalls()          общий кросс-файловый call pass
  ↓ AfterCalls              Go: переуказывает import-рёбра
  ↓ Resolvers               языко-специфичные проходы (member calls, dispatch)
  ↓ finalize()
  → Result{Nodes, Edges}
```

---

## MCP-сервер

Пакет `mcp/` и точка входа `cmd/mcp/` реализуют MCP-сервер (Streamable HTTP, spec 2025-03-26), который позволяет агентам (Claude Desktop, claude.ai, VS Code) запрашивать граф через стандартный протокол.

### Запуск

```bash
# Собрать бинарь
go build -o funcscan2mcp ./cmd/mcp

# Запустить
funcscan2mcp --graph graph.json --port 8765

# Или без сборки
go run ./cmd/mcp --graph graph.json
```

### Подключение к агенту

```json
// claude_desktop_config.json
{
  "mcpServers": {
    "funcscan2": {
      "type": "http",
      "url": "http://127.0.0.1:8765/mcp"
    }
  }
}
```

### Флаги

| Флаг | По умолчанию | Описание |
|------|-------------|----------|
| `--graph` | `graph.json` | Путь к graph.json (выход funcscan2) |
| `--host` | `127.0.0.1` | Адрес для прослушивания |
| `--port` | `8765` | Порт |
| `--path` | `/mcp` | HTTP-путь MCP endpoint |

### Инструменты (MCP tools)

| Tool | Описание |
|------|----------|
| `query_graph` | Keyword search + BFS/DFS обход, возвращает узлы и рёбра в текстовом виде |
| `affected` | Reverse BFS: кто вызывает / импортирует / зависит от узла |
| `get_node` | Полные данные узла по label или id |
| `get_neighbors` | Все прямые соседи с типами рёбер |
| `shortest_path` | BFS-путь между двумя узлами (directed/undirected) |
| `god_nodes` | Топ N узлов по количеству связей — ключевые абстракции |
| `graph_stats` | Количество узлов/рёбер, breakdown по confidence |

### Использование как библиотека

```go
import "github.com/notrobot1/funcscan2/mcp"

g, err := mcp.LoadGraph("graph.json")
h := mcp.NewMCPHandler(g)
http.Handle("/mcp", h)
```

### Формат graph.json

Сервер читает JSON-файл, который создаёт `extractors.Extract()`:

```go
type Result struct {
    Nodes []*base.Node `json:"nodes"`
    Edges []*base.Edge `json:"edges"`
}
```

Граф можно сохранить так:

```go
files, _ := extractors.CollectFiles("path/to/repo")
result, _ := extractors.Extract(files, extractors.Options{Root: "path/to/repo"})
data, _ := json.Marshal(result)
os.WriteFile("graph.json", data, 0644)
```

---

## Добавление нового языка

1. Создать подпакет `extractors/<lang>/`
2. Реализовать `Extract(path string) (*base.FileResult, error)` — per-file AST разбор
3. Создать `Language() base.Language` с полями:
   - `Name`, `Extensions`, `Extract` — обязательные
   - `Family` — для cross-language calls (например `"jvm"` для Java+Kotlin)
   - `Resolvers` — кросс-файловые проходы
4. Добавить `Register(<lang>.Language())` в `extractors/extract.go`

**Образец:** `extractors/go/language.go`

---

## Соответствие Python-оригиналу

| Функция | Python | Go | Статус |
|---------|--------|----|--------|
| C extraction | `extract.py extract_c` | `extractors/c` | ✅ functions, structs, includes |
| C++ extraction | `extract.py extract_cpp` | `extractors/cpp` | ✅ classes, methods, namespaces |
| C include resolution | `_resolve_c_include_edges` | `c/resolve.go`, `cpp/resolve.go` | ✅ |
| C++ out-of-line methods | `_attach_cpp_out_of_line_methods` | `cpp/resolve.go` | ✅ |
| C++ member calls | `_resolve_cpp_member_calls` | `cpp/resolve.go` | ✅ 2-tier confidence |
| Go extraction | `extract.py extract_python` (аналог) | `extractors/go` | ✅ полное |
| Java extraction | `extract.py extract_java` | `extractors/java` | ✅ полное |
| Java member calls | `_resolve_java_member_calls` | `java/resolve.go` | ✅ arity + 2-tier confidence |
| Java overload resolution | `_one()` | `pickOne()` | ✅ |
| Java static imports | `_import_java` isStatic | `walkImport` | ✅ |
| C# extraction | `extract.py extract_csharp` | `extractors/csharp` | ✅ полное |
| C# preprocessor | `_blank_csharp_preprocessor` | `preprocess.go` | ✅ полный порт |
| C# contextual names | `_escape_csharp_contextual_names` | `preprocess.go` | ✅ упрощённый |
| C# member calls | `_resolve_csharp_member_calls` | `csharp/resolve.go` | ✅ 4-tier confidence |
| C# constructor calls | `_resolve_csharp_constructor_calls` | `csharp/resolve.go` | ✅ |
| C# extension methods | `_resolve_csharp_extension_calls` | `csharp/resolve.go` | ✅ детекция + упрощённый resolver |
| C# namespace resolver | `CsharpNameResolver` | `resolveTypeWithNamespace()` | ✅ упрощённый (same-ns + using priority) |
| C# chained receivers | внутри member calls resolver | `resolveChainedCallsCS()` | ✅ 1 hop через `_ret` |
| Kotlin extraction | `extract.py extract_kotlin` | `extractors/kotlin` | ✅ полное |
| Kotlin import rewrite | `_resolve_kotlin_import_targets` | `kotlin/resolve.go` | ✅ |
| Kotlin member calls | `_resolve_kotlin_member_calls` | `kotlin/resolve.go` | ✅ object singletons |
| Kotlin qualified calls | `_resolve_kotlin_qualified_calls` | `kotlin/resolve.go` | ✅ |
| Kotlin chained receivers | — | `kotlin.go` recordNavCall | ✅ пробрасываются как raw calls |
| Interface dispatch | `interface_dispatch.py` | `base.ResolveInterfaceDispatch` | ✅ |
| confidence_score | везде | везде | ✅ |
| arity metadata | везде | везде | ✅ |
| references edges | `_semantic_reference_edge` | Java/C#/Kotlin extractors | ✅ field, param, return_type |
| Return type tracking | Java/C# | `metadata._ret` | ✅ Java, C#, Kotlin |
| Java chained receivers | `_java_ret` lookup | `resolveChainedCalls()` | ✅ 1 hop |
| Full CsharpNameResolver (scope_chain) | `CsharpNameResolver` | `csNameResolver` + `scope_chain` metadata | ✅ полный порт |
| C# `var` type inference | `_csharp_deferred_call` | `resolveVarTypes()` | ✅ `new T()` + `M<A>()` deferred |
| Generic type substitution | `_csharp_return_info` "#N" encoding | `type_params` metadata + `substituteReturnType()` | ✅ Java + C# |
