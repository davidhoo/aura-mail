export default {
  name: "Aura Mail",
  slug: "aura-mail",
  identifier: "net.liuweifeng.auramail",
  version: "0.3.1",
  icon: "resources/icon.png",
  devUrl: "http://localhost:5173",
  devCommand: "pnpm run dev:web",
  buildCommand: "pnpm run build:web",
  frontendDist: "dist",
  bindings: "mygo.ts",
  out: "build",
  updates: {
    publicKey: "AKWoZzL/E9qP9j27euGZpflM231QcJKFniRLry5DOCs=",
    github: "liuweifeng/aura-mail",
    tagPrefix: "v",
    changelog: "CHANGELOG.md",
    deltas: 3,
  },
  macos: {
    infoPlist: {
      CFBundleDevelopmentRegion: "zh-Hans",
      CFBundleLocalizations: ["zh-Hans", "zh-Hant", "en"],
      CFBundleAllowMixedLocalizations: true,
    },
  },
};
