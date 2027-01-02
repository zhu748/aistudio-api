#if defined(_WIN32) && defined(__x86_64__)
/*
 * Zig 0.17.1 mingw-w64 CRT ships mingw_cfguard_support.c referencing
 * __guard_dispatch_icall_dummy without compiling the companion x86_64
 * guard_dispatch assembly stub. Provide the standard x86_64 CFGuard
 * dummy trampoline (`jmpq *%rax`).
 */
__asm__(
    ".text\n"
    ".globl __guard_dispatch_icall_dummy\n"
    ".def __guard_dispatch_icall_dummy; .scl 2; .type 32; .endef\n"
    "__guard_dispatch_icall_dummy:\n"
    "    jmpq *%rax\n"
);
#endif
