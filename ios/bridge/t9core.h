// Go 解码核心（ios/bridge，c-archive）C 接口。
// 每个函数返回 JSON C 字符串，调用方用 t9_free 释放。格式见 bridge/main.go。
#ifndef T9CORE_H
#define T9CORE_H

#ifdef __cplusplus
extern "C" {
#endif

void t9_free(char *p);
char *t9_init(const char *lexPath, const char *modelPath);
char *t9_state(void);
char *t9_press_digit(int d);
char *t9_refresh_full(int gen);
char *t9_backspace(void);
char *t9_backspace_all(void);
char *t9_choose(int i, int whole);
char *t9_space(void);
char *t9_enter(void);
char *t9_insert_symbol(const char *s);
char *t9_sync_context(const char *before);
char *t9_commit_composition(void);
char *t9_reset(void);

#ifdef __cplusplus
}
#endif

#endif
