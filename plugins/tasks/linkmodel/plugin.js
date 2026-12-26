const MAX_IMAGE_N = 128;
const MAX_INPUT_IMAGE_BYTES = 20 * 1024 * 1024;

const MODELS = [
  "gemini-2.5-flash-image",
  "gemini-3-pro-image",
  "gemini-3.1-flash-image",
  "gemini-3.1-flash-lite-image",
  "gemini-nano-banana-2.1",
  "gpt-image-2",
  "gpt-image-2.5-flare",
  "gpt-image-2.5-sunburst",
  "gpt-image-2.6-flare",
  "gpt-image-2.6-sunburst",
];

const VISIONULAR_RATIOS = [
  { name: "1x1", val: 1.0 },
  { name: "3x2", val: 1.5 },
  { name: "2x3", val: 2 / 3 },
  { name: "4x3", val: 4 / 3 },
  { name: "3x4", val: 3 / 4 },
  { name: "5x4", val: 5 / 4 },
  { name: "4x5", val: 4 / 5 },
  { name: "16x9", val: 16 / 9 },
  { name: "9x16", val: 9 / 16 },
  { name: "21x9", val: 21 / 9 },
];

const VISIONULAR_SIZE_SET = new Set(
  VISIONULAR_RATIOS.map(function (item) {
    return item.name;
  })
);

const GPT_IMAGE_25_DIMENSIONS = {
  "1:1": "1024x1024",
  "16:9": "1792x1008",
  "9:16": "1008x1792",
  "3:2": "1536x1024",
  "2:3": "1024x1536",
  "4:3": "1280x960",
  "3:4": "960x1280",
  "21:9": "1792x1008",
  auto: "auto",
};

const GPT_IMAGE_2_DIMENSIONS = {
  "1:1": "1024x1024",
  "16:9": "1280x720",
  "9:16": "720x1280",
  "3:2": "1536x1024",
  "2:3": "1024x1536",
  "4:3": "1536x1024",
  "3:4": "1024x1536",
  "21:9": "1792x768",
  auto: "auto",
};

const GPT_CANONICAL_RATIOS = [
  { ratio: "1:1", value: 1.0 },
  { ratio: "3:2", value: 1.5 },
  { ratio: "2:3", value: 2 / 3 },
  { ratio: "4:3", value: 4 / 3 },
  { ratio: "3:4", value: 3 / 4 },
  { ratio: "16:9", value: 16 / 9 },
  { ratio: "9:16", value: 9 / 16 },
  { ratio: "21:9", value: 21 / 9 },
];

export const meta = {
  apiVersion: 1,
  key: "linkmodel",
  name: "LinkModel",
  icon: "text:LM",
  description: {
    en: "LinkModel async image generation for Gemini and GPT-Image models",
    zh: "LinkModel 异步图像生成，支持 Gemini 与 GPT-Image 模型",
  },
  version: "1.0.0",
  author: { name: "DolphinLitePark" },
  baseUrl: "https://api.linkmodel.ai",
  models: MODELS,
  fetchMode: "per_task",
  usageSchema: {
    image_count: {
      type: "number",
      unit: "count",
      unitLabel: { en: "image", zh: "张", "zh-TW": "張" },
      description: { en: "Image generation unit price", zh: "图片生成单价" },
    },
    quality: {
      enum: ["1K", "2K", "4K"],
      description: { en: "Output image quality", zh: "输出图片质量" },
    },
  },
  protocols: ["openai_image"],
};

function trimmed(value) {
  return String(value == null ? "" : value).trim();
}

function plainObject(value) {
  return value && typeof value === "object" && !Array.isArray(value) ? value : null;
}

function v1Base(baseUrl) {
  const base = trimmed(baseUrl).replace(/\/+$/, "");
  return base.endsWith("/v1") ? base : base + "/v1";
}

function isFilePlaceholder(value) {
  const obj = plainObject(value);
  return Boolean(obj && typeof obj.__fileRef === "string" && obj.__fileRef.trim());
}

function assertAllowedImageRef(raw) {
  const s = raw.trim();
  if (!s) return null;
  if (/^[a-z][a-z0-9+.-]*:/i.test(s) && !/^(?:https?:\/\/|data:)/i.test(s)) {
    throw new Error("Unsupported image URL scheme");
  }
  return s;
}

function extractSingleImageRef(item) {
  if (isFilePlaceholder(item)) return item;
  if (typeof item === "string") return assertAllowedImageRef(item);
  const obj = plainObject(item);
  if (!obj) return null;
  if (isFilePlaceholder(obj.url)) return obj.url;
  if (typeof obj.url === "string" && obj.url.trim()) return assertAllowedImageRef(obj.url);
  if (isFilePlaceholder(obj.image_url)) return obj.image_url;
  if (typeof obj.image_url === "string" && obj.image_url.trim()) return assertAllowedImageRef(obj.image_url);
  const nested = plainObject(obj.image_url);
  if (nested) {
    if (isFilePlaceholder(nested.url)) return nested.url;
    if (typeof nested.url === "string" && nested.url.trim()) return assertAllowedImageRef(nested.url);
  }
  return null;
}

function extractImageReferences(req) {
  const list = [];
  const pushVal = function (val) {
    if (val === undefined || val === null) return;
    if (Array.isArray(val)) {
      for (const item of val) {
        const ref = extractSingleImageRef(item);
        if (ref) list.push(ref);
      }
      return;
    }
    const ref = extractSingleImageRef(val);
    if (ref) list.push(ref);
  };
  for (const field of ["image", "image_url", "image_urls", "images", "reference_images", "input_image", "base_image_url"]) {
    pushVal(req[field]);
  }
  return list;
}

function mapVisionularSize(size) {
  if (!size || typeof size !== "string") {
    throw new Error('Invalid size parameter (expected a string like "16x9" or "1024x768")');
  }
  const normalized = size.toLowerCase().replace("*", "x").replace(":", "x").trim();
  if (VISIONULAR_SIZE_SET.has(normalized)) return normalized;
  if (normalized === "1k" || normalized === "2k" || normalized === "4k") return "1x1";
  const match = normalized.match(/^(\d+)x(\d+)$/);
  if (match) {
    const w = parseInt(match[1], 10);
    const h = parseInt(match[2], 10);
    if (!(w > 0) || !(h > 0)) throw new Error('Invalid size dimensions "' + size + '"');
    const ratio = w / h;
    let closest = VISIONULAR_RATIOS[0];
    let minDiff = Math.abs(ratio - closest.val);
    for (let i = 1; i < VISIONULAR_RATIOS.length; i++) {
      const diff = Math.abs(ratio - VISIONULAR_RATIOS[i].val);
      if (diff < minDiff) {
        minDiff = diff;
        closest = VISIONULAR_RATIOS[i];
      }
    }
    return closest.name;
  }
  throw new Error('Unsupported size "' + size + '"');
}

function cleanGptRatio(val) {
  if (!val || typeof val !== "string") return null;
  const s = val.trim().toLowerCase();
  if (s === "auto") return "auto";
  if (s === "landscape") return "16:9";
  if (s === "portrait") return "9:16";
  if (s === "square") return "1:1";
  const normalized = s.replace(/\//g, ":").replace(/-/g, ":").replace(/x/g, ":");
  return Object.prototype.hasOwnProperty.call(GPT_IMAGE_2_DIMENSIONS, normalized) ? normalized : null;
}

function closestGptRatio(ratio) {
  let closest = GPT_CANONICAL_RATIOS[0];
  let minDiff = Math.abs(ratio - closest.value);
  for (let i = 1; i < GPT_CANONICAL_RATIOS.length; i++) {
    const diff = Math.abs(ratio - GPT_CANONICAL_RATIOS[i].value);
    if (diff < minDiff) {
      minDiff = diff;
      closest = GPT_CANONICAL_RATIOS[i];
    }
  }
  return closest.ratio;
}

function qualityTierFromMaxEdge(maxDim) {
  if (maxDim >= 3000) return "4K";
  if (maxDim >= 1500) return "2K";
  return "1K";
}

function normalizeLinkModelGptImage(options) {
  const modelLower = trimmed(options.model).toLowerCase();
  const is25Or26 = modelLower.includes("gpt-image-2.5") || modelLower.includes("gpt-image-2.6");
  const is26 = modelLower.includes("gpt-image-2.6");
  const isGptImage2 = modelLower.includes("gpt-image-2") && !is25Or26;

  const qRaw = trimmed(options.quality || options.resolution).toLowerCase();
  let upstreamQuality;
  let billingQuality = "1K";
  if (!qRaw || qRaw === "auto") {
    upstreamQuality = isGptImage2 ? "medium" : "auto";
    billingQuality = "1K";
  } else if (qRaw === "low") {
    upstreamQuality = "low";
    billingQuality = "1K";
  } else if (qRaw === "medium" || qRaw === "standard" || qRaw === "1k" || qRaw === "sd") {
    upstreamQuality = "medium";
    billingQuality = "1K";
  } else if (qRaw === "high" || qRaw === "hd" || qRaw === "2k") {
    upstreamQuality = "high";
    billingQuality = "2K";
  } else if (qRaw === "4k") {
    upstreamQuality = "high";
    billingQuality = "4K";
  } else if (qRaw === "xhigh" || qRaw === "max") {
    upstreamQuality = is25Or26 ? qRaw : "high";
    billingQuality = "4K";
  } else {
    throw new Error('Unsupported quality "' + (options.quality || options.resolution) + '"');
  }

  let detectedRatio = "1:1";
  let exactWxH = null;
  const ratioFromExplicit = cleanGptRatio(options.aspectRatio);
  const ratioFromSize = cleanGptRatio(options.size);
  if (ratioFromExplicit) {
    detectedRatio = ratioFromExplicit;
  } else if (ratioFromSize) {
    detectedRatio = ratioFromSize;
  } else if (typeof options.size === "string" && options.size.trim()) {
    const s = options.size.trim().toLowerCase();
    if (s === "1k" || s === "2k" || s === "4k") {
      detectedRatio = "1:1";
      if (!qRaw) {
        upstreamQuality = s === "1k" ? "medium" : "high";
      }
    } else {
      const match = s.replace("*", "x").match(/^(\d+)x(\d+)$/);
      if (!match) throw new Error('Unsupported size "' + options.size + '"');
      const w = parseInt(match[1], 10);
      const h = parseInt(match[2], 10);
      if (!Number.isSafeInteger(w) || !Number.isSafeInteger(h) || w <= 0 || h <= 0) {
        throw new Error('Invalid size dimensions "' + options.size + '"');
      }
      detectedRatio = closestGptRatio(w / h);
      const candidate = w + "x" + h;
      if (candidate === "1024x1024" || candidate === "1536x1024" || candidate === "1024x1536") {
        exactWxH = candidate;
      } else if (is25Or26 && ["1792x1008", "1008x1792", "1280x960", "960x1280"].includes(candidate)) {
        exactWxH = candidate;
      } else if (!is25Or26 && ["2048x1152", "2048x2048", "2160x3840", "3840x2160"].includes(candidate)) {
        exactWxH = candidate;
      } else if (is26) {
        const w16 = Math.max(16, Math.round(w / 16) * 16);
        const h16 = Math.max(16, Math.round(h / 16) * 16);
        if (!Number.isSafeInteger(w16) || !Number.isSafeInteger(h16) || w16 <= 0 || h16 <= 0) {
          throw new Error('Invalid size dimensions "' + options.size + '"');
        }
        exactWxH = w16 + "x" + h16;
      }
    }
  }

  const finalSize = exactWxH || (is25Or26 ? GPT_IMAGE_25_DIMENSIONS[detectedRatio] : GPT_IMAGE_2_DIMENSIONS[detectedRatio]) || "1024x1024";
  // Bill the pixels actually sent. A quality word cannot keep a lower tier
  // when finalSize is a larger WxH. A bare 1k/2k/4k size token has no pixels,
  // so it bills the square this table actually sends.
  const px = /^(\d+)x(\d+)$/.exec(String(finalSize).toLowerCase());
  if (px) {
    const maxDim = Math.max(parseInt(px[1], 10), parseInt(px[2], 10));
    if (!Number.isSafeInteger(maxDim) || maxDim <= 0) throw new Error('Invalid size dimensions "' + finalSize + '"');
    billingQuality = qualityTierFromMaxEdge(maxDim);
  }
  return { size: finalSize, quality: upstreamQuality, billingQuality: billingQuality };
}

function resolveSizeAndQuality(req, modelName) {
  const modelLower = trimmed(modelName).toLowerCase();
  if (modelLower.includes("gpt-image")) {
    return normalizeLinkModelGptImage({
      size: req.size,
      aspectRatio: req.aspect_ratio || req.ratio,
      quality: req.quality,
      resolution: req.resolution,
      model: modelName,
    });
  }

  const rawQuality = req.quality || req.resolution;
  let rawSize = req.size;
  if (!rawSize && (req.aspect_ratio || req.ratio)) {
    rawSize = String(req.aspect_ratio || req.ratio);
  }

  let quality = "";
  if (rawQuality) {
    const qUpper = trimmed(rawQuality).toUpperCase();
    if (qUpper === "4K") quality = "4K";
    else if (qUpper === "2K" || qUpper === "HD" || qUpper === "HIGH") quality = "2K";
    else if (qUpper === "1K" || qUpper === "STANDARD" || qUpper === "LOW" || qUpper === "MEDIUM" || qUpper === "AUTO") quality = "1K";
    else throw new Error('Unsupported quality "' + rawQuality + '"');
  }

  if (typeof rawSize === "string" && rawSize.trim()) {
    const sUpper = rawSize.trim().toUpperCase();
    if (sUpper === "1K" || sUpper === "2K" || sUpper === "4K") {
      if (!quality) quality = sUpper;
      rawSize = "1x1";
    } else {
      const normalized = rawSize.toLowerCase().replace("*", "x").trim();
      const match = normalized.match(/^(\d+)x(\d+)$/);
      if (match && !quality) {
        const maxDim = Math.max(parseInt(match[1], 10), parseInt(match[2], 10));
        quality = qualityTierFromMaxEdge(maxDim);
      }
    }
  }

  const mappedSize = rawSize ? mapVisionularSize(rawSize) : "1x1";
  const effectiveQuality = modelLower.includes("gemini-2.5-flash-image") ? "1K" : quality || "1K";
  return { size: mappedSize, quality: effectiveQuality, billingQuality: effectiveQuality };
}

function isZeroCode(value) {
  return (typeof value === "number" && value === 0) || (typeof value === "string" && /^\s*0\s*$/.test(value));
}

function resolveRequestedImageCount(req) {
  const raw = req.n !== undefined && req.n !== null ? req.n : req.max_images;
  if (raw === undefined || raw === null || raw === "") return 1;
  let count;
  if (typeof raw === "number") {
    count = raw;
  } else if (typeof raw === "string") {
    const s = raw.trim();
    if (!/^\d+$/.test(s)) throw new Error("n must be an integer between 1 and " + MAX_IMAGE_N);
    count = Number(s);
  } else {
    throw new Error("n must be an integer between 1 and " + MAX_IMAGE_N);
  }
  if (!Number.isInteger(count) || count < 1 || count > MAX_IMAGE_N) {
    throw new Error("n must be an integer between 1 and " + MAX_IMAGE_N);
  }
  return count;
}

function collectValidImageEntries(rawBody) {
  const root = plainObject(rawBody);
  if (!root) return [];
  const entries = [];
  const pushEntry = function (item) {
    if (typeof item === "string") {
      const url = item.trim();
      if (url) entries.push({ url: url });
      return;
    }
    const obj = plainObject(item);
    if (!obj) return;
    const url = typeof obj.url === "string" ? obj.url.trim() : "";
    const b64 = typeof obj.b64_json === "string" ? obj.b64_json.trim() : "";
    if (!url && !b64) return;
    const entry = {};
    if (url) entry.url = url;
    if (b64) entry.b64_json = b64;
    if (typeof obj.revised_prompt === "string" && obj.revised_prompt.trim()) {
      entry.revised_prompt = obj.revised_prompt.trim();
    }
    entries.push(entry);
  };

  const data = root.data;
  if (Array.isArray(data)) {
    for (const item of data) pushEntry(item);
  } else {
    const dataObj = plainObject(data);
    if (dataObj) {
      if (Array.isArray(dataObj.output_images)) {
        for (const item of dataObj.output_images) pushEntry(item);
      } else if (Array.isArray(dataObj.images)) {
        for (const item of dataObj.images) pushEntry(item);
      } else if (Array.isArray(dataObj.data)) {
        for (const item of dataObj.data) pushEntry(item);
      } else if (typeof dataObj.url === "string" || typeof dataObj.b64_json === "string") {
        pushEntry(dataObj);
      }
    }
  }
  return entries;
}

function countImageArrayPayloads(items) {
  let urlCount = 0;
  let b64Count = 0;
  for (const item of items) {
    if (typeof item === "string") {
      if (item.trim()) urlCount += 1;
      continue;
    }
    const obj = plainObject(item);
    if (!obj) continue;
    if (typeof obj.url === "string" && obj.url.trim()) urlCount += 1;
    if (typeof obj.b64_json === "string" && obj.b64_json.trim()) b64Count += 1;
  }
  return Math.max(urlCount, b64Count);
}

function countDeliveredImages(rawBody) {
  const root = plainObject(rawBody);
  if (!root) return 0;
  const data = root.data;
  if (Array.isArray(data)) {
    return countImageArrayPayloads(data);
  }
  const dataObj = plainObject(data);
  if (!dataObj) return 0;
  if (Array.isArray(dataObj.output_images)) return countImageArrayPayloads(dataObj.output_images);
  if (Array.isArray(dataObj.images)) return countImageArrayPayloads(dataObj.images);
  if (Array.isArray(dataObj.data)) return countImageArrayPayloads(dataObj.data);
  if ((typeof dataObj.url === "string" && dataObj.url.trim()) || (typeof dataObj.b64_json === "string" && dataObj.b64_json.trim())) {
    return 1;
  }
  return 0;
}

export function buildSubmitRequest(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  const prompt = trimmed(req.prompt);
  if (!prompt) throw new Error("prompt is required");
  const modelName = trimmed(ctx.upstreamModel || ctx.model);
  if (!modelName) throw new Error("model is required");

  const count = resolveRequestedImageCount(req);
  const sq = resolveSizeAndQuality(req, modelName);
  const refImages = extractImageReferences(req);

  const body = {
    model: modelName,
    prompt: prompt,
    size: sq.size,
    quality: sq.quality,
  };
  if (count > 1) {
    body.max_images = count;
  }
  if (refImages.length > 0) {
    body.images = refImages;
  }
  if (req.seed !== undefined && req.seed !== null) {
    body.seed = req.seed;
  }
  if (typeof req.user === "string" && req.user.trim()) {
    body.user = req.user.trim();
  }

  return {
    url: v1Base(ctx.baseUrl) + "/images/generations",
    method: "POST",
    headers: {
      Authorization: "Bearer " + ctx.apiKey,
      "Content-Type": "application/json",
    },
    body: body,
  };
}

export function parseSubmitResponse(_ctx, resp) {
  const body = plainObject(resp && resp.body);
  if (!body) throw new Error("invalid submit response body");
  if (!isZeroCode(body.code)) {
    const msg = trimmed(body.msg || body.message || (plainObject(body.error) && body.error.message)) || "image submission failed";
    throw new Error(msg);
  }
  const data = plainObject(body.data);
  const taskId = trimmed(data && data.task_id);
  if (!taskId) throw new Error("task_id is empty");
  return { taskId: taskId, taskData: body };
}

export function extractUsage(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  const modelName = trimmed(ctx.upstreamModel || ctx.model);
  const count = resolveRequestedImageCount(req);
  const sq = resolveSizeAndQuality(req, modelName);
  return {
    image_count: count,
    quality: sq.billingQuality,
  };
}

function qualityFromDeliveredBody(body) {
  const root = plainObject(body) || {};
  const data = plainObject(root.data) || root;
  const images = [];
  if (Array.isArray(data.output_images)) images.push.apply(images, data.output_images);
  if (Array.isArray(data.images)) images.push.apply(images, data.images);
  if (Array.isArray(data.data)) images.push.apply(images, data.data);
  else if (Array.isArray(root.data)) images.push.apply(images, root.data);
  images.push(data);
  let maxDim = 0;
  function consider(w, h) {
    if (Number.isFinite(w) && Number.isFinite(h) && w > 0 && h > 0) maxDim = Math.max(maxDim, w, h);
  }
  function considerSize(size) {
    const match = /^(\d+)x(\d+)$/i.exec(String(size || "").trim());
    if (match) consider(parseInt(match[1], 10), parseInt(match[2], 10));
  }
  considerSize(data.size);
  for (const image of images) {
    const item = plainObject(image) || {};
    considerSize(item.size);
    consider(Number(item.width), Number(item.height));
  }
  if (!Number.isSafeInteger(maxDim) || maxDim <= 0) return null;
  return qualityTierFromMaxEdge(maxDim);
}

export function extractUsageOnComplete(_task, _taskResult, body) {
  const facts = {};
  const delivered = countDeliveredImages(body);
  if (delivered > 0 && delivered <= MAX_IMAGE_N) facts.image_count = delivered;
  const quality = qualityFromDeliveredBody(body);
  if (quality) facts.quality = quality;
  return facts;
}

export function buildQueryRequest(ctx) {
  return {
    url: v1Base(ctx.baseUrl) + "/images/generations/" + encodeURIComponent(ctx.taskId),
    method: "GET",
    headers: {
      Authorization: "Bearer " + ctx.apiKey,
    },
  };
}

export function parseTaskResult(_ctx, body) {
  const root = plainObject(body);
  if (!root) return { status: "UNKNOWN", reason: "invalid poll response" };
  const data = plainObject(root.data);
  const rawStatus = trimmed(data && data.status).toLowerCase();
  if (!rawStatus) {
    if (root.code !== undefined && !isZeroCode(root.code)) {
      return { status: "FAILURE", reason: trimmed(root.msg || root.message) || "upstream returned error" };
    }
    return { status: "UNKNOWN", reason: "missing task status" };
  }
  if (rawStatus === "success" || rawStatus === "succeeded" || rawStatus === "completed") {
    const entries = collectValidImageEntries(root);
    if (entries.length > 0) {
      return {
        status: "SUCCESS",
        progress: "100%",
        url: entries[0].url || "",
      };
    }
    const errMsg = trimmed(data.fail_reason || data.error_message || (plainObject(data.error) && data.error.message) || root.msg);
    if (errMsg) return { status: "FAILURE", reason: errMsg };
    return { status: "UNKNOWN", reason: "upstream reported success without output url" };
  }
  if (
    rawStatus === "failed" ||
    rawStatus === "failure" ||
    rawStatus === "error" ||
    rawStatus === "cancelled" ||
    rawStatus === "canceled" ||
    rawStatus === "expired"
  ) {
    const reason =
      trimmed(data.fail_reason || data.error_message || data.message || (plainObject(data.error) && data.error.message) || root.msg) ||
      "image generation failed";
    return { status: "FAILURE", reason: reason };
  }
  if (rawStatus === "queued" || rawStatus === "pending" || rawStatus === "submitted" || rawStatus === "waiting") {
    return { status: "QUEUED" };
  }
  if (rawStatus === "processing" || rawStatus === "running" || rawStatus === "in_progress") {
    return { status: "IN_PROGRESS" };
  }
  return { status: "UNKNOWN", reason: "unrecognized status: " + rawStatus };
}

export const protocols = {
  openai_image: {
    decodeRequest: function (ctx) {
      const model = trimmed(ctx.model);
      if (!model) throw new Error("model is required");
      let req = {};
      const uploads = [];
      if (ctx.body && ctx.body.kind === "json") {
        req = plainObject(ctx.body.value);
        if (!req) throw new Error("request body must be an object");
      } else if (ctx.body && ctx.body.kind === "multipart") {
        const fields = ctx.body.fields || {};
        for (const name of Object.keys(fields)) {
          if (fields[name].length > 1) throw new Error(name + " must be provided once");
          req[name] = fields[name][0];
        }
        for (const numKey of ["n", "max_images", "seed"]) {
          if (req[numKey] === undefined) continue;
          if (typeof req[numKey] === "string" && req[numKey].trim() === "") {
            delete req[numKey];
            continue;
          }
          const parsedNum = Number(req[numKey]);
          if (!Number.isFinite(parsedNum)) throw new Error(numKey + " must be a valid number");
          req[numKey] = parsedNum;
        }
        for (const file of ctx.body.files || []) {
          if (!/^image(\[\d*\])?$/.test(file.field)) throw new Error(file.field + " is not supported");
          const mimeType = trimmed(file.mimeType).toLowerCase();
          uploads.push({
            __fileRef: file.ref,
            encoding: "dataUrl",
            mimeType: /^image\/[a-z0-9.+-]+$/.test(mimeType) ? mimeType : "image/png",
            maxBytes: MAX_INPUT_IMAGE_BYTES,
          });
        }
      } else {
        throw new Error("JSON or multipart body required");
      }

      if (req.stream !== undefined && req.stream !== null && req.stream !== false && req.stream !== "false") {
        throw new Error("stream is not supported for this model");
      }
      if (req.response_format !== undefined && req.response_format !== null && req.response_format !== "url" && req.response_format !== "b64_json") {
        throw new Error("response_format must be url or b64_json");
      }
      const prompt = trimmed(req.prompt);
      if (!prompt) throw new Error("prompt is required");

      const count = resolveRequestedImageCount(req);
      const modelForValidation = trimmed(ctx.upstreamModel || model);
      resolveSizeAndQuality(req, modelForValidation);

      const refs = extractImageReferences(req).concat(uploads);
      if (ctx.operation === "edit" && refs.length === 0) {
        throw new Error("image is required");
      }

      const requestBody = { model: model, prompt: prompt, n: count };
      for (const key of ["size", "quality", "resolution", "aspect_ratio", "ratio", "seed", "user"]) {
        if (Object.prototype.hasOwnProperty.call(req, key) && req[key] !== undefined && req[key] !== null) {
          requestBody[key] = req[key];
        }
      }
      if (refs.length > 0) {
        requestBody.images = refs;
      }

      return {
        kind: "submit",
        model: model,
        action: refs.length > 0 ? "image_to_image" : "text_to_image",
        requestBody: requestBody,
      };
    },
    render: function (_ctx, task) {
      const entries = collectValidImageEntries(task && task.data);
      return {
        created: Number((task && task.created_at) || 0) || Math.floor(Date.now() / 1000),
        data: entries,
      };
    },
  },
};
