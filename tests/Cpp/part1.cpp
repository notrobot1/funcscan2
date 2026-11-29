#include <cstdio>
#include <functional>
#include <memory>

using OpFn = int (*)(int);

/* Перекрёстные объявления из part2.cpp */
int crossTransform(int x);
int crossTransform(int x, int salt);
int mutualAlpha(int n);
int mutualBeta(int n);
void deadSink(int x);

struct StageHandler {
    virtual ~StageHandler() = default;
    virtual int handle(int v) const = 0;
};

struct ShiftStage final : StageHandler {
    int handle(int v) const override {
        return (v << 1) ^ 0x3C;
    }
};

struct ScaleStage final : StageHandler {
    int handle(int v) const override {
        return crossTransform(v, 5);
    }
};

/* Не вызывается — проверка на ложные рёбра и мёртвый код */
struct DeadStage final : StageHandler {
    int handle(int v) const override {
        deadSink(v);
        return v + 777;
    }
};

/* Шаблон с косвенным вызовом переданного вызываемого объекта */
template <typename Callable>
int applyTwice(Callable&& fn, int val) {
    int once = fn(val);
    return fn(once);
}

/* Взаимная рекурсия через std::function и указатели */
static std::function<int(int)> g_alpha_hook;
static OpFn g_beta_ptr = nullptr;

int mutualAlpha(int n) {
    if (n <= 0) {
        return 1;
    }
    /* Косвенный вызов через указатель на функцию из part2.cpp */
    OpFn target = g_beta_ptr ? g_beta_ptr : mutualBeta;
    return n + target(n - 1);
}

static int invokeHook(int n) {
    return g_alpha_hook ? g_alpha_hook(n) : mutualAlpha(n);
}

/* Точка входа, вызываемая из part2.cpp */
int runCppEngine(int seed) {
    g_beta_ptr = mutualBeta;
    g_alpha_hook = [](int k) -> int {
        return (k <= 0) ? 2 : mutualAlpha(k - 1) + 4;
    };

    std::unique_ptr<StageHandler> h1 = std::make_unique<ShiftStage>();
    std::unique_ptr<StageHandler> h2 = std::make_unique<ScaleStage>();

    /* Виртуальный вызов + шаблон с лямбдой */
    int v1 = h1->handle(seed);
    int v2 = applyTwice([&h2](int x) { return h2->handle(x); }, v1);

    /* Выбор между перегрузками и косвенным вызовом */
    int v3 = (v2 & 1) ? invokeHook((v2 % 4) + 1) : crossTransform(v2);

    (void)sizeof(DeadStage);
    return v3;
}
