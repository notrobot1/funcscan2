#include <stdio.h>

typedef int (*op_fn)(int);

/* Объявления функций из part1.c */
extern int run_engine(int seed);
extern int ping_step(int n);

/* Внутренние функции part2.c */
static int leaf_adjust(int x) {
    return (x ^ 0x13) + 4;
}

int cross_add_mul(int x) {
    return leaf_adjust(x) * 2;
}

int cross_xor_fold(int x) {
    int hi = (x >> 4) & 0xFF;
    int lo = x & 0x0F;
    return leaf_adjust(hi ^ lo);
}

int mutual_pong(int n) {
    if (n <= 0) {
        return 0;
    }
    /* Обратный косвенный вызов в part1.c */
    op_fn back = ping_step;
    return back(n - 1) - 1;
}

int mutual_ping(int n) {
    if (n <= 0) {
        return 2;
    }
    return mutual_pong(n - 1) + 3;
}

/* Недостижимая функция в другой единице трансляции */
void dead_external_sink(int x) {
    printf("dead: %d\n", x);
}

/* Таблица диспетчеризации */
static op_fn dispatch_table[2] = {
    cross_add_mul,
    cross_xor_fold
};

static int invoke_slot(int slot, int val) {
    int idx = (slot < 0) ? 0 : (slot & 1);
    op_fn fn = dispatch_table[idx];
    return fn(val);
}

int main(void) {
    int r1 = invoke_slot(0, 7);
    int r2 = run_engine(r1);
    int r3 = invoke_slot(1, r2);

    printf("results: %d, %d, %d\n", r1, r2, r3);
    return 0;
}
