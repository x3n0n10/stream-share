// Renders the pictures in pkg/slate/assets. Needs Node and Playwright with Chromium.
// Usage: node tools/slate-assets/render.js
//
// The beams copy the Suite's web/src/components/Beams.jsx (dark theme). Text that
// changes per slate is drawn later by ffmpeg; only fixed artwork belongs here.
const { chromium } = require("playwright");
const fs = require("fs");
const path = require("path");

const root = path.join(__dirname, "../..");
const out = path.join(root, "pkg/slate/assets");
const logo = fs.readFileSync(path.join(root, "assets/logo.svg"), "utf8").replace("<svg ", '<svg width="64" height="64" ');
const font = fs.readFileSync(path.join(out, "Manrope-800.ttf")).toString("base64");

// 220x140 px larger than the slate: pkg/slate crops a random part of it, so the
// beams sit somewhere else on every render.
const beams = `
<div style="position:relative;width:1500px;height:860px;overflow:hidden;background:linear-gradient(170deg,#0f2318,#08100c 55%,#0c1a13)">
  <svg style="position:absolute;left:110px;top:70px;overflow:visible" width="1280" height="720" viewBox="0 0 1000 562.5"><g transform="translate(150 -45)">
    <g stroke="#65c86b" stroke-width="110" stroke-linecap="round" opacity=".6" style="filter:blur(40px)">
      <line x1="-592" y1="-260" x2="860" y2="330"/><line x1="-592" y1="330" x2="860" y2="330"/><line x1="-592" y1="920" x2="860" y2="330"/>
    </g>
    <polygon points="830,180 830,480 1060,330" fill="#9bf89f" opacity=".75" style="filter:blur(34px)"/>
  </g></svg>
</div>`;

// Laid over the beams, darkest on the text side, to keep text readable.
const shade = `<div style="width:1280px;height:720px;background:linear-gradient(90deg,#08100ce6 25%,#08100c66 62%,transparent)"></div>`;

const brand = `<div style="width:max-content;display:flex;align-items:center;gap:19px">${logo}
  <span style="font:800 34px Manrope;letter-spacing:-.01em;color:#eaf5ec">StreamShare</span></div>`;

const tile = (style, inner) =>
  `<div style="width:408px;height:408px;border-radius:36px;box-sizing:border-box;display:flex;align-items:center;justify-content:center;${style}">${inner}</div>`;
const waves = `<svg width="260" height="260" viewBox="0 0 24 24" fill="none" stroke="#65c86b" stroke-width="1.6" stroke-linecap="round">
  <circle cx="12" cy="12" r="2.2" fill="#9bf89f" stroke="none"/>
  <path d="M8.1 15.9a5.5 5.5 0 0 1 0-7.8M15.9 8.1a5.5 5.5 0 0 1 0 7.8M4.9 19.1a10 10 0 0 1 0-14.2M19.1 4.9a10 10 0 0 1 0 14.2"/></svg>`;

const pictures = {
  "beams.png": beams,
  "shade.png": shade,
  "brand.png": brand,
  "tile.png": tile("background:#cfd6d1", ""), // light, so dark logos read; not white, so white ones do too
  "tile-radio.png": tile("background:#16251c;border:1.5px solid #ffffff1c", waves),
};

(async () => {
  const browser = await chromium.launch();
  const page = await browser.newPage({ viewport: { width: 1500, height: 860 } });
  for (const [name, html] of Object.entries(pictures)) {
    await page.setContent(`<style>@font-face{font-family:Manrope;font-weight:800;src:url(data:font/ttf;base64,${font})}
      html,body{margin:0;background:transparent}</style>${html}`);
    await page.evaluate(() => document.fonts.ready);
    await page.locator("body > div").screenshot({ path: path.join(out, name), omitBackground: true });
  }
  await browser.close();
})();
