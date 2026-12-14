// fixtures-visuals.ts — the wire bodies behind the chat's SHOWS rail, for
// visuals.spec.ts. They live in ui/src/components/visuals/wireFixtures.ts so the
// UI's own vitest can feed the exact same bodies through the app's parser (the UI
// image builds from ui/ alone and cannot import from e2e/).
export * from "../../ui/src/components/visuals/wireFixtures";
