// Restore both defined and absent browser globals after a test fixture.
export function preserveGlobals(...keys: string[]) {
  const saved = keys.map(key => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const)
  return () => {
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else Reflect.deleteProperty(globalThis, key)
    }
  }
}
