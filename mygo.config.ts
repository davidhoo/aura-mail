export default {
  name: "Aura Mail",
  slug: "aura-mail",
  identifier: "net.liuweifeng.auramail",
  version: "0.1.0",
  icon: "resources/icon.png",
  devUrl: "http://localhost:5173",
  devCommand: "pnpm run dev:web",
  buildCommand: "pnpm run build:web",
  frontendDist: "dist",
  bindings: "mygo.ts",
  out: "build",
  macos: {
    infoPlist: {
      CFBundleDevelopmentRegion: "zh-Hans",
      CFBundleLocalizations: ["zh-Hans", "zh-Hant", "en"],
      CFBundleAllowMixedLocalizations: true,
    },
  },
};
