#include <stdio.h>
#include <stddef.h>

typedef int (*op_fn)(int);
typedef op_fn (*selector_fn)(int);

/* Внешние функции из part2.c */
extern int cross_add_mul(int x);
extern int cross_xor_fold(int x);
extern int mutual_ping(int n);
extern int mutual_pong(int n);
extern void dead_external_sink(int x);

typedef struct {
    const char *name;
    op_fn primary;
    op_fn secondary;
} route_t;

/* Макрос скрывает прямой вызов за вызовом через указатель */
#define CALL_INDIRECT(fp, arg) ((fp) ? (fp)(arg) : -1)

/* Статическая функция внутри единицы трансляции */
static int local_shift(int v) {
    return (v << 1) ^ 0x5A;
}

static int local_scale(int v) {
    return (v * 3) - 7;
}

/* Никогда не вызывается — полезно для проверки reachability / dead code */
static int dead_local_helper(int v) {
    (void)dead_external_sink;
    return v + 999;
}

/* Взаимная рекурсия через глобальные указатели */
static op_fn g_ping_ptr = NULL;
static op_fn g_pong_ptr = NULL;

int ping_step(int n) {
    if (n <= 0) {
        return 1;
    }
    /* Косвенный вызов mutual_pong через указатель */
    op_fn next = g_pong_ptr ? g_pong_ptr : mutual_pong;
    return n + next(n - 1);
}

static int wrap_mutual_ping(int n) {
    return mutual_ping(n);
}

/* Функция высшего порядка: принимает указатель и возвращает указатель */
op_fn pick_pipeline(int mode, op_fn fallback) {
    route_t table[2] = {
        { "even_route", local_shift, cross_add_mul },
        { "odd_route",  local_scale, cross_xor_fold }
    };

    size_t idx = (mode < 0) ? 0u : (size_t)(mode & 1);
    op_fn chosen = (mode % 3 == 0) ? table[idx].primary : table[idx].secondary;

    if (!chosen) {
        return fallback ? fallback : local_shift;
    }
    return chosen;
}

/* Точка входа, вызываемая из part2.c */
int run_engine(int seed) {
    g_ping_ptr = mutual_pong;
    g_pong_ptr = wrap_mutual_ping;

    selector_fn sel = pick_pipeline;
    op_fn stage1 = sel(seed, local_shift);
    op_fn stage2 = sel(seed + 1, local_scale);

    int a = CALL_INDIRECT(stage1, seed);
    int b = CALL_INDIRECT(stage2, a);

    /* Выбор между двумя косвенными функциями через тернарный оператор */
    op_fn branch = (b & 1) ? ping_step : wrap_mutual_ping;
    int c = branch((b % 5) + 2);

    (void)dead_local_helper;
    return c;
}
