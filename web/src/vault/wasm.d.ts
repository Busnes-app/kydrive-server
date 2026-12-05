// Generated at build time by vite.config.ts (vaultWasm): the hashed asset URL and its SHA-384.
declare module 'virtual:vault-wasm' {
  export const url: string;
  export const integrity: string;
}

// Go's wasm_exec.js (a copy of this Go's, imported by main.tsx) defines Go on globalThis.
declare class Go {
  importObject: WebAssembly.Imports;
  run(instance: WebAssembly.Instance): Promise<void>;
}
