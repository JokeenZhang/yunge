async function extractTabPayload() {
  const html = document.documentElement.outerHTML;
  const title = document.title || "";
  const url = location.href;
  const imgEls = Array.from(document.querySelectorAll("img"));
  const seen = new Set();
  const assets = [];
  let totalAssetBytes = 0;
  const maxTotalAssetBytes = 40 * 1024 * 1024;

  for (const img of imgEls) {
    if (assets.length >= 40 || totalAssetBytes >= maxTotalAssetBytes) {
      break;
    }
    const src = img.currentSrc || img.src || "";
    if (!src || src.startsWith("data:") || seen.has(src)) {
      continue;
    }
    seen.add(src);
    try {
      const resp = await fetch(src, { credentials: "include" });
      if (!resp.ok) {
        continue;
      }
      const blob = await resp.blob();
      if (blob.size > 10 * 1024 * 1024 || totalAssetBytes + blob.size > maxTotalAssetBytes) {
        continue;
      }
      totalAssetBytes += blob.size;
      const dataUrl = await new Promise((resolve, reject) => {
        const reader = new FileReader();
        reader.onload = () => resolve(reader.result);
        reader.onerror = reject;
        reader.readAsDataURL(blob);
      });
      assets.push({
        url: src,
        mimeType: blob.type || "application/octet-stream",
        dataUrl: String(dataUrl)
      });
    } catch {
      // Skip cross-origin images blocked by CORS.
    }
  }
  return { url, title, html, assets };
}

if (typeof window !== "undefined") {
  window.__yungeExtractTabPayload = extractTabPayload;
}
