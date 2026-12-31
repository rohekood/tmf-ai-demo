import type { TestingLibraryMatchers } from '@testing-library/jest-dom/matchers';

// vitest 5 gave Assertion a second type parameter (R, T), so the augmentation that ships with
// @testing-library/jest-dom (one parameter) no longer merges. Declare the same merge here with
// the vitest 5 signature. Interface merging is the only way to extend vitest's types, hence the
// targeted lint disables: T must be declared to match, and the bodies are empty by design.
declare module 'vitest' {
  // eslint-disable-next-line @typescript-eslint/no-unused-vars, @typescript-eslint/no-empty-object-type
  interface Assertion<R extends void | Promise<void> = void, T = unknown>
    extends TestingLibraryMatchers<unknown, R> {}
  // eslint-disable-next-line @typescript-eslint/no-empty-object-type
  interface AsymmetricMatchersContaining extends TestingLibraryMatchers<unknown, void> {}
}
