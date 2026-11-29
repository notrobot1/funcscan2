#include <array>
#include <cstdio>
#include <functional>

/* Объявление из part1.cpp */
int runCppEngine(int seed);
int mutualAlpha(int n);

namespace hidden_ops {

static int foldBits(int x) {
    int upper = (x >> 3) & 0x7F;
    int lower = x & 0x07;
    return (upper ^ lower) + 3;
}

template <typename T>
T scaleValue(T x, T factor) {
    return static_cast<T>(x * factor + 1);
}

} // namespace hidden_ops

/* Две перегрузки с одинаковым именем */
int crossTransform(int x) {
    return hidden_ops::scaleValue(hidden_ops::foldBits(x), 2);
}

int crossTransform(int x, int salt) {
    return hidden_ops::foldBits(x ^ salt) + salt;
}

int mutualBeta(int n) {
    if (n <= 0) {
        return 0;
    }
    /* Обратный косвенный вызов через std::function в part1.cpp */
    std::function<int(int)> back = mutualAlpha;
    return back(n - 1) - 1;
}

/* Недостижимая функция в другом файле */
void deadSink(int x) {
    std::printf("dead sink: %d\n", x);
}

int main() {
    std::array<std::function<int(int)>, 2> pipeline = {
        [](int a) { return crossTransform(a); },
        [](int b) { return crossTransform(b, 9); }
    };

    int r1 = pipeline[0](6);
    int r2 = runCppEngine(r1);
    int r3 = pipeline[1](r2);

    std::printf("cpp results: %d, %d, %d\n", r1, r2, r3);
    return 0;
}
