const GPT_IMAGE_MODELS = ["gpt-image-2"];
const SEEDREAM_AND_GEMINI_IMAGE_MODELS = [
  "doubao-seedream-5.5",
  "doubao-seedream-5.0-pro",
  "gemini-3.1-flash-image-preview",
  "gemini-3-pro-image-preview",
  "gemini-3-pro-image-preview-edit",
];
const IMAGE_MODELS = GPT_IMAGE_MODELS.concat(SEEDREAM_AND_GEMINI_IMAGE_MODELS);
const VIDEO_MODELS = ["wan3.0-video", "MiniMax-H3", "MiniMax-H3-Max"];
const ALL_MODELS = IMAGE_MODELS.concat(VIDEO_MODELS);

const MAX_IMAGES = 128;
const MAX_VIDEO_SECONDS = 30;
const MAX_INPUT_IMAGE_BYTES = 20 * 1024 * 1024;

const IMAGE_COUNT_SCHEMA = {
  type: "number",
  unit: "count",
  unitLabel: { en: "image", zh: "张", "zh-TW": "張" },
  description: { en: "Image generation unit price", zh: "图片生成单价" },
};

const TIER_QUALITY_SCHEMA = {
  enum: ["1K", "2K", "4K"],
  enumLabels: {
    "1K": { en: "1K", zh: "1K" },
    "2K": { en: "2K", zh: "2K" },
    "4K": { en: "4K", zh: "4K" },
  },
  description: { en: "Output image quality", zh: "输出图片质量" },
};

const VIDEO_SECONDS_SCHEMA = {
  type: "number",
  unit: "second",
  description: { en: "Video generation unit price", zh: "视频生成单价" },
};

const VIDEO_RESOLUTION_SCHEMA = {
  enum: ["480P", "720P", "768P", "1080P", "2K"],
  enumLabels: {
    "480P": { en: "480P", zh: "480P" },
    "720P": { en: "720P", zh: "720P" },
    "768P": { en: "768P", zh: "768P" },
    "1080P": { en: "1080P", zh: "1080P" },
    "2K": { en: "2K", zh: "2K" },
  },
  description: { en: "Output video resolution", zh: "输出视频分辨率" },
};

export const meta = {
  apiVersion: 1,
  key: "qihu360-media",
  name: "Qihoo 360 Media",
  description: {
    en: "Qihoo 360 unified image and video generation gateway",
    zh: "360 统一图像与视频生成网关",
  },
  version: "1.0.0",
  author: { name: "QuantumNous" },
  baseUrl: "https://api.360.cn",
  models: ALL_MODELS,
  fetchMode: "per_task",
  protocols: [
    { name: "openai_image", models: IMAGE_MODELS },
    { name: "openai_video", models: VIDEO_MODELS },
  ],
  usageSchema: {
    image_count: IMAGE_COUNT_SCHEMA,
    quality: TIER_QUALITY_SCHEMA,
    seconds: VIDEO_SECONDS_SCHEMA,
    resolution: VIDEO_RESOLUTION_SCHEMA,
  },
  usageProfiles: [
    {
      models: IMAGE_MODELS,
      schema: {
        image_count: IMAGE_COUNT_SCHEMA,
        quality: TIER_QUALITY_SCHEMA,
      },
    },
    {
      models: VIDEO_MODELS,
      schema: {
        seconds: VIDEO_SECONDS_SCHEMA,
        resolution: VIDEO_RESOLUTION_SCHEMA,
      },
    },
  ],
};

const IMAGE_MODEL_PROTOCOLS = {
  "gpt-image-2": { family: "gpt", editOnly: false },
  "doubao-seedream-5.5": { family: "seedream", editOnly: false, isSeedream55: true },
  "doubao-seedream-5.0-pro": { family: "seedream", editOnly: false, isSeedream55: false },
  "doubao-seedream-5-0-lite": { family: "seedream", editOnly: false, isSeedream55: false },
  "doubao-seedream-4-5": { family: "seedream", editOnly: false, isSeedream55: false },
  "gemini-3.1-flash-image-preview": { family: "gemini", editOnly: false },
  "gemini-3-pro-image-preview": { family: "gemini", editOnly: false },
  "gemini-2.5-flash-image-preview": { family: "gemini", editOnly: false },
  "gemini-3.1-flash-image-preview-edit": { family: "gemini", editOnly: true },
  "gemini-3-pro-image-preview-edit": { family: "gemini", editOnly: true },
};

const IMAGE_REF_FIELDS = ["image", "images", "image_url", "image_urls"];

const PROTO_KEYS = Object.assign(Object.create(null), {
  ["__proto__"]: true,
  constructor: true,
  prototype: true,
});

function foldExtraKey(key) {
  return String(key).trim().toLowerCase().replace(/[_-]/g, "");
}

function isProtoPollutionKey(key) {
  const raw = String(key).trim();
  const lower = raw.toLowerCase();
  if (lower === "__proto__" || lower === "constructor" || lower === "prototype" || PROTO_KEYS[lower] === true) {
    return true;
  }
  if (/^[_-]+/.test(raw) || /[_-]+$/.test(raw)) {
    const folded = foldExtraKey(raw);
    if (folded === "proto" || folded === "constructor" || folded === "prototype") {
      return true;
    }
  }
  return false;
}

const PROTECTED_EXTRA_COMPACT_FIELDS = {
  model: true,
  provider: true,
  qihu360providerpolicy: true,
  apikey: true,
  apibase: true,
  authorization: true,
  headers: true,
  baseurl: true,
  endpoint: true,
  extrabody: true,
  isnativepassthrough: true,
};

const REJECTED_EXTRA_COMPACT_FIELDS = {
  n: true,
  maximages: true,
  numimages: true,
  imagecount: true,
  candidatecount: true,
  numberofimages: true,
  samplecount: true,
  imageconfig: true,
  generationconfig: true,
  imagesize: true,
  sequentialimagegeneration: true,
  sequentialimagegenerationoptions: true,
  layerdecomposition: true,
  layerdecompositionoptions: true,
};

const CANONICAL_EXTRA_AXIS_KEYS = {
  size: "size",
  quality: "quality",
  videoquality: "video_quality",
  resolution: "resolution",
  duration: "duration",
  durationseconds: "duration_seconds",
  seconds: "seconds",
  parameters: "parameters",
  input: "input",
  audio: "audio",
  generateaudio: "generate_audio",
  role: "role",
  ratio: "ratio",
  aspectratio: "aspect_ratio",
  image: "image",
  images: "images",
  imageurl: "image_url",
  imageurls: "image_urls",
  imgurl: "img_url",
  firstframe: "first_frame",
  firstframeimage: "first_frame_image",
  firstframeurl: "first_frame_url",
  lastframe: "last_frame",
  lastframeimage: "last_frame_image",
  lastframeurl: "last_frame_url",
  lastframeimageurl: "last_frame_image_url",
  endframe: "end_frame",
  endframeimage: "end_frame_image",
  inputimage: "input_image",
  inputreference: "input_reference",
  referenceimages: "reference_images",
  refimages: "ref_images",
  video: "video",
  videourl: "video_url",
  videourls: "video_urls",
  inputvideo: "input_video",
  referencevideo: "reference_video",
  referencevideos: "reference_videos",
  refvideo: "ref_video",
  refvideos: "ref_videos",
  audiourl: "audio_url",
  referenceaudio: "reference_audio",
  referenceaudios: "reference_audios",
  file: "file",
  files: "files",
  fileurl: "file_url",
  fileurls: "file_urls",
  link: "link",
  links: "links",
  linkurl: "link_url",
  linkurls: "link_urls",
  content: "content",
  media: "media",
  type: "type",
  url: "url",
  prompt: "prompt",
  negativeprompt: "negative_prompt",
  promptextend: "prompt_extend",
  enablepromptexpansion: "enable_prompt_expansion",
  shottype: "shot_type",
};

const MAX_EXTRA_DEPTH = 32;

const FRAME_FIELDS = ["image", "image_url", "image_base64", "first_frame", "first_frame_image", "first_frame_url", "input_image", "input_reference"];
const LAST_FIELDS = ["last_frame", "last_frame_image", "last_frame_url", "last_frame_image_url", "end_frame", "end_frame_image"];
const REFERENCE_FIELDS = ["reference_images", "ref_images", "images"];
const VIDEO_FIELDS = ["video", "video_url", "input_video", "reference_videos", "ref_videos"];
const AUDIO_FIELDS = ["audio_url", "reference_audio", "reference_audios"];

const REFERENCE_RATIOS = ["adaptive", "21:9", "16:9", "4:3", "1:1", "3:4", "9:16"];
const WAN3_RESOLUTIONS = ["480P", "720P", "1080P"];
const VIDEO_RESOLUTIONS = ["480P", "720P", "768P", "1080P", "2K"];

const MINIMAX_H3_CONTRACTS = {
  "minimax-h3": { minDuration: 4, maxDuration: 15, resolutions: ["768P", "2K"], defaultResolution: "768P", defaultDuration: 5 },
  "minimax-h3-max": { minDuration: 5, maxDuration: 15, resolutions: ["480P", "768P"], defaultResolution: "768P", defaultDuration: 5 },
};

function trimmed(value) {
  return typeof value === "string" ? value.trim() : "";
}

function plainObject(value) {
  return value && typeof value === "object" && !Array.isArray(value) ? value : null;
}

function stripVendorPrefix(model) {
  const raw = trimmed(model);
  const slash = raw.lastIndexOf("/");
  return slash >= 0 ? raw.slice(slash + 1) : raw;
}

function resolveImageProtocol(model, upstreamModel) {
  const candidates = [stripVendorPrefix(model), stripVendorPrefix(upstreamModel)];
  for (const candidate of candidates) {
    const key = candidate.toLowerCase();
    if (Object.prototype.hasOwnProperty.call(IMAGE_MODEL_PROTOCOLS, key)) {
      return IMAGE_MODEL_PROTOCOLS[key];
    }
  }
  return null;
}

function isImageModel(model, upstreamModel) {
  return resolveImageProtocol(model, upstreamModel) !== null;
}

function resolveMinimaxContract(model, upstreamModel) {
  const candidates = [stripVendorPrefix(model), stripVendorPrefix(upstreamModel)];
  for (const candidate of candidates) {
    const key = candidate.toLowerCase();
    if (Object.prototype.hasOwnProperty.call(MINIMAX_H3_CONTRACTS, key)) {
      return MINIMAX_H3_CONTRACTS[key];
    }
  }
  return null;
}

function isWan3Model(model, upstreamModel) {
  const candidates = [stripVendorPrefix(model).toLowerCase(), stripVendorPrefix(upstreamModel).toLowerCase()];
  return candidates.includes("wan3.0-video") || candidates.includes("wan-3.0");
}

function versionedBase(baseUrl) {
  const base = trimmed(baseUrl)
    .replace(/\/+$/, "")
    .replace(/\/images\/(?:generations|edits)$/, "")
    .replace(/\/videos\/async_generations$/, "");
  return base.endsWith("/v1") ? base : base + "/v1";
}

function authHeaders(apiKey) {
  const headers = { "Content-Type": "application/json" };
  const key = trimmed(apiKey);
  if (key) headers.Authorization = "Bearer " + key;
  return headers;
}

function sanitizeExtraValue(value, label, depth) {
  if (depth > MAX_EXTRA_DEPTH) {
    throw new Error(label + " extra_body exceeds maximum nesting depth");
  }
  if (Array.isArray(value)) {
    return value.map(function (item) {
      return sanitizeExtraValue(item, label, depth + 1);
    });
  }
  const obj = plainObject(value);
  if (!obj) return value;

  const out = {};
  const seenFolded = Object.create(null);
  const seenTarget = Object.create(null);
  for (const key of Object.keys(obj)) {
    const lower = key.toLowerCase();
    if (isProtoPollutionKey(key)) {
      continue;
    }
    const compact = foldExtraKey(key);
    if (Object.prototype.hasOwnProperty.call(REJECTED_EXTRA_COMPACT_FIELDS, compact)) {
      throw new Error(label + " extra_body must not contain '" + key + "'");
    }
    if (depth === 0 && Object.prototype.hasOwnProperty.call(PROTECTED_EXTRA_COMPACT_FIELDS, compact)) {
      continue;
    }
    if (seenFolded[lower] === true) {
      throw new Error(label + " extra_body contains duplicate key '" + key + "'");
    }
    seenFolded[lower] = true;

    const targetKey = Object.prototype.hasOwnProperty.call(CANONICAL_EXTRA_AXIS_KEYS, compact) ? CANONICAL_EXTRA_AXIS_KEYS[compact] : key;
    if (isProtoPollutionKey(targetKey)) {
      continue;
    }
    if (seenTarget[targetKey] === true) {
      throw new Error(label + " extra_body contains duplicate key '" + key + "'");
    }
    seenTarget[targetKey] = true;

    Object.defineProperty(out, targetKey, {
      value: sanitizeExtraValue(obj[key], label, depth + 1),
      writable: true,
      enumerable: true,
      configurable: true,
    });
  }
  return out;
}

function cloneSafePlainObject(src, overrides) {
  const out = {};
  if (src && typeof src === "object") {
    for (const k of Object.keys(src)) {
      if (isProtoPollutionKey(k)) continue;
      Object.defineProperty(out, k, {
        value: src[k],
        writable: true,
        enumerable: true,
        configurable: true,
      });
    }
  }
  if (overrides && typeof overrides === "object") {
    for (const k of Object.keys(overrides)) {
      if (isProtoPollutionKey(k)) continue;
      Object.defineProperty(out, k, {
        value: overrides[k],
        writable: true,
        enumerable: true,
        configurable: true,
      });
    }
  }
  return out;
}

function copySafeExtraBody(value, label) {
  if (value === undefined || value === null) return {};
  const obj = plainObject(value);
  if (!obj) throw new Error(label + " extra_body must be an object");
  return sanitizeExtraValue(obj, label, 0);
}

function isFileRefObject(value) {
  return Boolean(plainObject(value) && typeof value.__fileRef === "string" && value.__fileRef.trim());
}

function extractImageReferenceList(value) {
  if (value === undefined || value === null) return [];
  const items = Array.isArray(value) ? value : [value];
  const out = [];
  for (const item of items) {
    if (isFileRefObject(item)) {
      out.push(item);
      continue;
    }
    const str = typeof item === "string" ? item.trim() : plainObject(item) ? trimmed(item.url || item.image_url) : "";
    if (!str) throw new Error("Invalid 360 input image");
    assertNoForbiddenMediaScheme(str);
    out.push(str);
  }
  return out;
}

function dedupeReferences(list) {
  const seen = Object.create(null);
  const out = [];
  for (const item of list) {
    if (typeof item === "string") {
      if (seen["s:" + item]) continue;
      seen["s:" + item] = true;
      out.push(item);
    } else if (isFileRefObject(item)) {
      const refKey = "f:" + item.__fileRef;
      if (seen[refKey]) continue;
      seen[refKey] = true;
      out.push(item);
    }
  }
  return out;
}

function normalizeGptSize(req) {
  const rawSize = trimmed(req.size);
  const rawAspect = trimmed(req.aspect_ratio || req.aspectRatio || req.ratio);
  const candidate = (rawSize || rawAspect).toLowerCase();
  if (!candidate) return undefined;
  if (candidate === "auto" || candidate === "1024x1024" || candidate === "1536x1024" || candidate === "1024x1536") {
    return candidate;
  }
  if (candidate === "1k" || candidate === "2k" || candidate === "4k") {
    return "1024x1024";
  }
  const aspectMap = {
    "1:1": "1024x1024",
    "1x1": "1024x1024",
    "3:2": "1536x1024",
    "3x2": "1536x1024",
    "4:3": "1536x1024",
    "4x3": "1536x1024",
    "16:9": "1536x1024",
    "16x9": "1536x1024",
    "21:9": "1536x1024",
    "21x9": "1536x1024",
    "2:3": "1024x1536",
    "2x3": "1024x1536",
    "3:4": "1024x1536",
    "3x4": "1024x1536",
    "9:16": "1024x1536",
    "9x16": "1024x1536",
  };
  if (aspectMap[candidate]) return aspectMap[candidate];
  const dims = /^(\d{2,5})\s*[xX*×]\s*(\d{2,5})$/.exec(candidate);
  if (dims) {
    const w = Number(dims[1]);
    const h = Number(dims[2]);
    if (w > 0 && h > 0) {
      if (w === h) return "1024x1024";
      return w > h ? "1536x1024" : "1024x1536";
    }
  }
  return rawSize || undefined;
}

function normalizeGptQuality(value, rawSize) {
  if (value !== undefined && value !== null && value !== "" && typeof value !== "string") {
    throw new Error("Unsupported quality value for gpt-image-2");
  }
  const raw = trimmed(value).toLowerCase();
  if (!raw) {
    const sizeTier = trimmed(rawSize).toLowerCase();
    if (sizeTier === "4k") return { upstream: "high", billing: "4K" };
    if (sizeTier === "2k") return { upstream: "high", billing: "2K" };
    if (sizeTier === "1k") return { upstream: "medium", billing: "1K" };
    return { upstream: "auto", billing: "1K" };
  }
  if (raw === "auto" || raw === "standard") return { upstream: "auto", billing: "1K" };
  if (raw === "low") return { upstream: "low", billing: "1K" };
  if (raw === "medium" || raw === "1k" || raw === "sd") return { upstream: "medium", billing: "1K" };
  if (raw === "high" || raw === "hd" || raw === "2k") return { upstream: "high", billing: "2K" };
  if (raw === "4k" || raw === "xhigh" || raw === "max") return { upstream: "high", billing: "4K" };
  throw new Error('Unsupported quality "' + value + '"');
}

function normalizeGeminiQualityToken(value) {
  if (value === undefined || value === null || value === "") return "";
  if (typeof value !== "string") {
    throw new Error('Unsupported quality "' + value + '"');
  }
  const upper = value.trim().toUpperCase();
  if (!upper) return "";
  if (upper === "4K") return "4K";
  if (upper === "2K" || upper === "HD" || upper === "HIGH") return "2K";
  if (upper === "1K" || upper === "STANDARD" || upper === "LOW" || upper === "MEDIUM" || upper === "AUTO") return "1K";
  throw new Error('Unsupported quality "' + value + '"');
}

function classifyGeminiResolutionTier(value) {
  const tier = classifySizeTier(value);
  if (tier) return tier;
  if (typeof value !== "string") return "";
  const upper = value.trim().toUpperCase();
  if (upper === "HD" || upper === "HIGH") return "2K";
  if (upper === "STANDARD" || upper === "LOW" || upper === "MEDIUM" || upper === "AUTO") return "1K";
  return "";
}

function parseMultipartJsonObjectField(req, fieldName, label) {
  if (typeof req[fieldName] !== "string") return;
  const raw = req[fieldName].trim();
  if (raw === "") {
    delete req[fieldName];
    return;
  }
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch (cause) {
    throw new Error(label + " must be a JSON object", { cause });
  }
  const obj = plainObject(parsed);
  if (!obj) {
    throw new Error(label + " must be a JSON object");
  }
  req[fieldName] = obj;
}

function classifySizeTier(value) {
  const s = trimmed(value);
  if (!s) return "";
  const upper = s.toUpperCase();
  if (upper === "4K" || upper === "3K") return "4K";
  if (upper === "2K") return "2K";
  if (upper === "1K" || upper === "1.5K") return "1K";
  const dims = /^(\d{2,5})\s*[xX*×]\s*(\d{2,5})$/.exec(s);
  if (dims) {
    const w = Number(dims[1]);
    const h = Number(dims[2]);
    if (Number.isFinite(w) && Number.isFinite(h) && w > 0 && h > 0) {
      const maxDim = Math.max(w, h);
      if (maxDim >= 3072) return "4K";
      if (maxDim >= 1537) return "2K";
      return "1K";
    }
  }
  return "";
}

const SIZE_TIER_RANK = { "1K": 1, "2K": 2, "4K": 3 };

function highestSizeTier(values) {
  let best = "";
  let bestRank = 0;
  for (const val of values) {
    const tier = classifySizeTier(val);
    if (tier && SIZE_TIER_RANK[tier] > bestRank) {
      best = tier;
      bestRank = SIZE_TIER_RANK[tier];
    }
  }
  return best;
}

function resolveImageCount(req) {
  if (req.n === undefined || req.n === null || req.n === "") return 1;
  let parsed;
  if (typeof req.n === "number") {
    parsed = req.n;
  } else if (typeof req.n === "string") {
    const s = req.n.trim();
    if (!/^\d+$/.test(s)) throw new Error("n must be an integer between 1 and " + MAX_IMAGES);
    parsed = Number(s);
  } else {
    throw new Error("n must be an integer between 1 and " + MAX_IMAGES);
  }
  if (!Number.isInteger(parsed) || parsed < 1 || parsed > MAX_IMAGES) {
    throw new Error("n must be an integer between 1 and " + MAX_IMAGES);
  }
  return parsed;
}

function normalizeImageEntry(item) {
  const rec = plainObject(item);
  if (!rec) return null;
  const url = trimmed(rec.url);
  const b64 = trimmed(rec.b64_json);
  if (!url && !b64) return null;
  const entry = {};
  if (url) entry.url = url;
  if (b64) entry.b64_json = b64;
  if (trimmed(rec.revised_prompt)) entry.revised_prompt = trimmed(rec.revised_prompt);
  return entry;
}

function collectValidImageEntries(payload) {
  const obj = plainObject(payload);
  if (!obj) return [];
  if (Array.isArray(obj.data)) {
    const out = [];
    for (const item of obj.data) {
      const entry = normalizeImageEntry(item);
      if (entry) out.push(entry);
    }
    return out;
  }
  const single = normalizeImageEntry(obj.data);
  return single ? [single] : [];
}

function countDeliveredImages(payload) {
  const obj = plainObject(payload);
  if (!obj) return 0;
  if (Array.isArray(obj.data)) {
    let urlCount = 0;
    let b64Count = 0;
    for (const item of obj.data) {
      const rec = plainObject(item);
      if (!rec) continue;
      if (trimmed(rec.url)) urlCount += 1;
      if (trimmed(rec.b64_json)) b64Count += 1;
    }
    return Math.max(urlCount, b64Count);
  }
  const single = plainObject(obj.data);
  if (single && (trimmed(single.url) || trimmed(single.b64_json))) {
    return 1;
  }
  return 0;
}

const FOLDED_URL_VALUE_KEYS = Object.assign(Object.create(null), {
  url: true,
  imageurl: true,
  imgurl: true,
  videourl: true,
  audiourl: true,
  inputvideo: true,
  file: true,
  fileurl: true,
  link: true,
  linkurl: true,
});

const FOLDED_VIDEO_KEYS = Object.assign(Object.create(null), {
  video: true,
  videourl: true,
  videourls: true,
  inputvideo: true,
  referencevideo: true,
  referencevideos: true,
  refvideo: true,
  refvideos: true,
});

const FOLDED_ALL_MEDIA_KEYS = Object.assign(Object.create(null), FOLDED_VIDEO_KEYS, {
  image: true,
  images: true,
  imageurl: true,
  imageurls: true,
  imgurl: true,
  imgurls: true,
  imagebase64: true,
  inputimage: true,
  inputreference: true,
  firstframe: true,
  firstframeimage: true,
  firstframeurl: true,
  lastframe: true,
  lastframeimage: true,
  lastframeurl: true,
  lastframeimageurl: true,
  endframe: true,
  endframeimage: true,
  referenceimage: true,
  referenceimages: true,
  refimage: true,
  refimages: true,
  mask: true,
  audiourl: true,
  audiourls: true,
  inputaudio: true,
  referenceaudio: true,
  referenceaudios: true,
  refaudio: true,
  refaudios: true,
  url: true,
  file: true,
  files: true,
  fileurl: true,
  fileurls: true,
  link: true,
  links: true,
  linkurl: true,
  linkurls: true,
});

function mediaUrl(value) {
  if (isFileRefObject(value)) return value;
  if (typeof value === "string") {
    const s = value.trim();
    return s || "";
  }
  const obj = plainObject(value);
  if (!obj) return "";
  const direct = obj.url || obj.image_url || obj.video_url || obj.audio_url || obj.file || obj.link;
  if (direct) return mediaUrl(direct);
  for (const k of Object.keys(obj)) {
    if (FOLDED_URL_VALUE_KEYS[foldExtraKey(k)] === true) {
      const found = mediaUrl(obj[k]);
      if (found) return found;
    }
  }
  return "";
}

function listedUrls(value) {
  if (value === undefined || value === null) return [];
  const items = Array.isArray(value) ? value : [value];
  const out = [];
  for (const item of items) {
    const url = mediaUrl(item);
    if (url) out.push(url);
  }
  return out;
}

function uniqueStrings(items) {
  const seen = Object.create(null);
  const out = [];
  for (const item of items) {
    if (!item) continue;
    const key = typeof item === "string" ? "s:" + item : isFileRefObject(item) ? "f:" + item.__fileRef : "";
    if (!key || seen[key]) continue;
    seen[key] = true;
    out.push(item);
  }
  return out;
}

function assertNoForbiddenMediaScheme(url) {
  if (typeof url !== "string") return;
  const s = url.trim();
  if (!s) return;
  if (/^[a-z][a-z0-9+.-]*:/i.test(s) && !/^(?:https?:\/\/|data:)/i.test(s)) {
    throw new Error("Unsupported media URL scheme: asset://, file://, javascript:, and non-HTTP(S)/data schemes are rejected by Qihoo 360");
  }
}

function assertMediaValueScheme(val, depth) {
  if (depth > MAX_EXTRA_DEPTH || val === undefined || val === null) return;
  if (typeof val === "string") {
    assertNoForbiddenMediaScheme(val);
    return;
  }
  if (Array.isArray(val)) {
    for (const item of val) assertMediaValueScheme(item, depth + 1);
    return;
  }
  const obj = plainObject(val);
  if (!obj || isFileRefObject(obj)) return;
  const extracted = mediaUrl(obj);
  if (typeof extracted === "string") assertNoForbiddenMediaScheme(extracted);
  assertContainerMediaSchemes(obj, depth + 1);
}

function assertContainerMediaSchemes(container, depth) {
  if (depth > MAX_EXTRA_DEPTH || container === undefined || container === null) return;
  if (Array.isArray(container)) {
    for (const item of container) assertContainerMediaSchemes(item, depth + 1);
    return;
  }
  const obj = plainObject(container);
  if (!obj || isFileRefObject(obj)) return;
  for (const key of Object.keys(obj)) {
    if (isProtoPollutionKey(key)) continue;
    const fk = foldExtraKey(key);
    const val = obj[key];
    if (FOLDED_ALL_MEDIA_KEYS[fk] === true || (fk === "audio" && typeof val !== "boolean")) {
      assertMediaValueScheme(val, depth + 1);
    } else if (fk === "media" || fk === "content") {
      if (Array.isArray(val)) {
        for (const item of val) {
          if (typeof item === "string") {
            assertNoForbiddenMediaScheme(item);
          } else {
            const part = plainObject(item);
            if (part && foldExtraKey(part.type || "") !== "text") {
              assertMediaValueScheme(part, depth + 1);
            } else if (part) {
              assertContainerMediaSchemes(part, depth + 1);
            }
          }
        }
      } else if (plainObject(val)) {
        assertMediaValueScheme(val, depth + 1);
      }
    } else if (plainObject(val) || Array.isArray(val)) {
      assertContainerMediaSchemes(val, depth + 1);
    }
  }
}

function isAllowedMediaUrl(url, kind) {
  if (!url) return false;
  if (isFileRefObject(url)) return kind === "image";
  if (typeof url !== "string") return false;
  const s = url.trim();
  if (/^[a-z][a-z0-9+.-]*:/i.test(s) && !/^(?:https?:\/\/|data:)/i.test(s)) return false;
  if (/^https?:\/\//i.test(s)) return true;
  if (kind === "image") {
    return /^data:image\//i.test(s) || /^[A-Za-z0-9+/=\r\n]+$/.test(s);
  }
  if (kind === "video") return /^data:video\//i.test(s);
  if (kind === "audio") return /^data:audio\//i.test(s);
  return false;
}

function parsePositiveNumber(value) {
  if (typeof value === "number") {
    return Number.isFinite(value) && value > 0 ? value : null;
  }
  if (typeof value === "string" && value.trim()) {
    const parsed = Number(value.trim());
    return Number.isFinite(parsed) && parsed > 0 ? parsed : null;
  }
  return null;
}

function parseNonNegativeNumber(value) {
  if (typeof value === "number") {
    return Number.isFinite(value) && value >= 0 ? value : null;
  }
  if (typeof value === "string" && value.trim()) {
    const parsed = Number(value.trim());
    return Number.isFinite(parsed) && parsed >= 0 ? parsed : null;
  }
  return null;
}

function parseVideoResolutionToken(val, allowWxH) {
  if (typeof val !== "string" || !val.trim()) throw new Error("Invalid 360 video resolution");
  const text = val.trim();
  const upper = text.toUpperCase();
  if (VIDEO_RESOLUTIONS.includes(upper)) {
    return { resolution: upper, ratio: undefined };
  }
  if (allowWxH) {
    const dims = /^(\d{2,5})\s*[xX*×]\s*(\d{2,5})$/.exec(text);
    if (dims) {
      const w = Number(dims[1]);
      const h = Number(dims[2]);
      if (!Number.isInteger(w) || !Number.isInteger(h) || w <= 0 || h <= 0) {
        throw new Error("Unsupported 360 video size: " + text);
      }
      const shortSide = Math.min(w, h);
      const longSide = Math.max(w, h);
      if (shortSide > 1440 || longSide > 2048) {
        throw new Error("Unsupported 360 Wan3 video resolution size: " + text);
      }
      let resolution = "480P";
      if (shortSide >= 1080 || longSide >= 1440) resolution = "1080P";
      else if (shortSide >= 720 || longSide >= 960) resolution = "720P";

      let ratio;
      if (w === h) ratio = "1:1";
      else {
        const aspect = w / h;
        if (Math.abs(aspect - 16 / 9) < 0.08) ratio = "16:9";
        else if (Math.abs(aspect - 9 / 16) < 0.08) ratio = "9:16";
        else if (Math.abs(aspect - 4 / 3) < 0.08) ratio = "4:3";
        else if (Math.abs(aspect - 3 / 4) < 0.08) ratio = "3:4";
      }
      return { resolution: resolution, ratio: ratio };
    }
  }
  throw new Error("Unsupported 360 video resolution: " + upper);
}

function normalizeVideoBillingAxes(req, wan3) {
  const extra = copySafeExtraBody(req.extra_body, "360 video");
  const parameters = copySafeExtraBody(req.parameters, "360 video parameters");
  const extraParams = plainObject(extra.parameters) || {};

  const rawDurations = [
    req.duration_seconds,
    req.duration,
    req.seconds,
    parameters.duration,
    parameters.duration_seconds,
    parameters.seconds,
    extra.duration,
    extra.duration_seconds,
    extra.seconds,
    extraParams.duration,
    extraParams.duration_seconds,
    extraParams.seconds,
  ].filter(function (v) {
    return v !== undefined && v !== null && v !== "";
  });
  let duration;
  if (rawDurations.length > 0) {
    const parsed = [];
    for (const val of rawDurations) {
      if (typeof val !== "number" && typeof val !== "string") {
        throw new Error("360 video duration must be positive");
      }
      const trimmedVal = typeof val === "string" ? val.trim() : val;
      if (trimmedVal === "") throw new Error("360 video duration must be positive");
      const n = Number(trimmedVal);
      if (!Number.isFinite(n)) {
        throw new Error("360 video duration must be between 1 and " + MAX_VIDEO_SECONDS);
      }
      if (wan3 && n === -1) {
        parsed.push(-1);
        continue;
      }
      if (!Number.isInteger(n) || n <= 0 || n > MAX_VIDEO_SECONDS) {
        throw new Error("360 video duration must be an integer between 1 and " + MAX_VIDEO_SECONDS);
      }
      parsed.push(n);
    }
    for (let i = 1; i < parsed.length; i++) {
      if (parsed[i] !== parsed[0]) throw new Error("Conflicting 360 video duration");
    }
    duration = parsed[0];
  }

  const rawResolutions = [
    req.resolution,
    req.size,
    req.quality,
    req.video_quality,
    parameters.resolution,
    parameters.size,
    parameters.quality,
    parameters.video_quality,
    extra.resolution,
    extra.size,
    extra.quality,
    extra.video_quality,
    extraParams.resolution,
    extraParams.size,
    extraParams.quality,
    extraParams.video_quality,
  ].filter(function (v) {
    return v !== undefined && v !== null && v !== "";
  });
  let resolution;
  let inferredRatio;
  if (rawResolutions.length > 0) {
    const parsed = [];
    for (const val of rawResolutions) {
      const tok = parseVideoResolutionToken(val, Boolean(wan3));
      parsed.push(tok.resolution);
      if (tok.ratio) {
        if (inferredRatio && inferredRatio !== tok.ratio) {
          throw new Error("Conflicting 360 video aspect ratio in size");
        }
        inferredRatio = tok.ratio;
      }
    }
    for (let i = 1; i < parsed.length; i++) {
      if (parsed[i] !== parsed[0]) throw new Error("Conflicting 360 video resolution");
    }
    resolution = parsed[0];
  }

  const checkAudioField = function (val) {
    if (val === undefined || val === null) return undefined;
    if (typeof val === "boolean") return val;
    if (typeof val === "string") return undefined;
    throw new Error("Invalid 360 video audio flag");
  };
  const rawAudio = [
    checkAudioField(req.audio),
    req.generate_audio,
    plainObject(req.metadata) ? req.metadata.generate_audio : undefined,
    parameters.generate_audio,
    checkAudioField(parameters.audio),
    extra.generate_audio,
    checkAudioField(extra.audio),
    extraParams.generate_audio,
    checkAudioField(extraParams.audio),
  ].filter(function (v) {
    return v !== undefined && v !== null;
  });
  let generateAudio;
  if (rawAudio.length > 0) {
    for (const val of rawAudio) {
      if (typeof val !== "boolean") throw new Error("Invalid 360 video audio flag");
      if (val !== rawAudio[0]) throw new Error("Conflicting 360 video audio flag");
    }
    generateAudio = rawAudio[0];
  }

  return { duration: duration, resolution: resolution, inferredRatio: inferredRatio, generateAudio: generateAudio };
}

function classifyMinimaxMedia(req, extra) {
  const content = Array.isArray(req.content) ? req.content : [];
  let frames = [];
  for (const key of FRAME_FIELDS) frames = frames.concat(listedUrls(req[key]));
  let lasts = [];
  for (const key of LAST_FIELDS) lasts = lasts.concat(listedUrls(req[key]));
  let refs = [];
  for (const key of REFERENCE_FIELDS) refs = refs.concat(listedUrls(req[key]));
  let videos = [];
  for (const key of VIDEO_FIELDS) videos = videos.concat(listedUrls(req[key]));
  let audios = [];
  for (const key of AUDIO_FIELDS) audios = audios.concat(listedUrls(req[key]));
  if (typeof req.audio === "string") audios = audios.concat(listedUrls(req.audio));

  const contentFirst = [];
  const contentLast = [];
  const contentRefs = [];
  const bare = [];
  const contentVideos = [];
  const contentAudios = [];

  for (const item of content) {
    const part = plainObject(item);
    if (!part || part.type === "text") continue;
    const role = part.role;
    if (part.type === "video_url" || role === "reference_video") {
      if (part.type !== "video_url" || (role !== undefined && role !== "reference_video")) {
        throw new Error("Invalid 360 MiniMax video_url content item");
      }
      const url = mediaUrl(part.video_url || part.url);
      if (!url) throw new Error("Missing video_url in content item");
      assertNoForbiddenMediaScheme(url);
      contentVideos.push(url);
    } else if (part.type === "audio_url" || role === "reference_audio") {
      if (part.type !== "audio_url" || (role !== undefined && role !== "reference_audio")) {
        throw new Error("Invalid 360 MiniMax audio_url content item");
      }
      const url = mediaUrl(part.audio_url || part.url);
      if (!url) throw new Error("Missing audio_url in content item");
      assertNoForbiddenMediaScheme(url);
      contentAudios.push(url);
    } else if (part.type === "image_url") {
      const url = mediaUrl(part.image_url || part.url);
      if (!url) throw new Error("Missing image_url in content item");
      assertNoForbiddenMediaScheme(url);
      if (role === "reference_image") contentRefs.push(url);
      else if (role === "first_frame") contentFirst.push(url);
      else if (role === "last_frame" || role === "end_frame") contentLast.push(url);
      else if (role === undefined) bare.push(url);
      else throw new Error("Unsupported image role: " + String(role));
    } else {
      throw new Error("Unsupported 360 MiniMax content item type: " + String(part.type));
    }
  }

  for (const url of frames.concat(lasts, refs, videos, audios)) {
    assertNoForbiddenMediaScheme(url);
  }

  if (extra.role !== undefined && extra.role !== "reference") {
    throw new Error("360 MiniMax extra_body.role must be reference when set");
  }
  const referenceRole = extra.role === "reference";

  const allVideos = uniqueStrings(videos.concat(contentVideos));
  const allAudios = uniqueStrings(audios.concat(contentAudios));
  const bareAreReference = referenceRole || allVideos.length > 0 || allAudios.length > 0 || refs.length > 0 || contentRefs.length > 0;
  const referenceImages = uniqueStrings(refs.concat(contentRefs, bareAreReference ? bare : []));
  const leading = uniqueStrings(frames.concat(contentFirst, bareAreReference ? [] : bare));
  const trailing = uniqueStrings(lasts.concat(contentLast));

  const hasReference = referenceImages.length > 0 || allVideos.length > 0 || allAudios.length > 0 || referenceRole;
  const hasFrame = leading.length > 0 || trailing.length > 0;

  if (hasReference && hasFrame) {
    throw new Error("360 MiniMax reference media cannot be mixed with first/last frame");
  }
  if (!hasReference && !hasFrame) return null;

  if (hasReference) {
    if (!referenceImages.length && !allVideos.length && !allAudios.length) {
      throw new Error("360 MiniMax reference mode requires at least one reference media item");
    }
    if (referenceImages.length > 9 || allVideos.length > 3 || allAudios.length > 3) {
      throw new Error("360 MiniMax reference media exceeds limits (max 9 images, 3 videos, 3 audios)");
    }
    for (const url of referenceImages) {
      if (!isAllowedMediaUrl(url, "image")) throw new Error("Invalid 360 MiniMax reference image URL");
    }
    for (const url of allVideos) {
      if (!isAllowedMediaUrl(url, "video")) throw new Error("Invalid 360 MiniMax reference video URL");
    }
    for (const url of allAudios) {
      if (!isAllowedMediaUrl(url, "audio")) throw new Error("Invalid 360 MiniMax reference audio URL");
    }
    return { mode: "reference", images: referenceImages, videos: allVideos, audios: allAudios };
  }

  if (trailing.length > 0 && leading.length === 0) {
    throw new Error("360 MiniMax last_frame requires first_frame");
  }
  const images = uniqueStrings(leading.concat(trailing));
  if (!images.length || images.length > 2) {
    throw new Error("360 MiniMax frame mode supports 1 or 2 images");
  }
  for (const url of images) {
    if (!isAllowedMediaUrl(url, "image")) throw new Error("Invalid 360 MiniMax frame image URL");
  }
  return { mode: "frame", images: images, videos: [], audios: [] };
}

function resolveMinimaxReferenceRatio(req, extra) {
  const values = [req.ratio, req.aspect_ratio, extra.ratio].filter(function (v) {
    return v !== undefined && v !== null && v !== "";
  });
  for (const val of values) {
    if (typeof val !== "string" || !REFERENCE_RATIOS.includes(val)) {
      throw new Error("Unsupported 360 MiniMax reference ratio: " + String(val));
    }
    if (val !== values[0]) throw new Error("Conflicting 360 MiniMax reference ratio");
  }
  return values.length > 0 ? values[0] : "adaptive";
}

function extractWan3MediaFromSources(sources) {
  const media = [];
  const pushMedia = function (url, type) {
    if (!url) return;
    assertNoForbiddenMediaScheme(url);
    for (const existing of media) {
      if (existing.type === type && existing.url === url) return;
    }
    media.push({ type: type, url: url });
  };
  const normalizeImageRole = function (role, fallback) {
    const norm = trimmed(role).toLowerCase();
    if (norm === "first_frame") return "first_frame";
    if (norm === "last_frame" || norm === "end_frame") return "last_frame";
    if (norm === "reference_image") return "reference_image";
    return fallback;
  };
  const listMappings = [
    ["reference_images", "reference_image"],
    ["ref_images", "reference_image"],
    ["reference_videos", "reference_video"],
    ["ref_videos", "reference_video"],
    ["refVideos", "reference_video"],
    ["video_urls", "reference_video"],
    ["reference_audios", "reference_audio"],
    ["files", "file"],
    ["file_urls", "file"],
    ["links", "link"],
    ["link_urls", "link"],
  ];

  for (const src of sources) {
    const obj = plainObject(src);
    if (!obj) continue;
    if (Array.isArray(obj.content)) {
      for (const item of obj.content) {
        const part = plainObject(item);
        if (!part) continue;
        const type = String(part.type || "");
        if (type === "image_url") {
          pushMedia(mediaUrl(part.image_url || part.url), normalizeImageRole(part.role, "reference_image"));
        } else if (type === "video_url" || foldExtraKey(part.role || "") === "referencevideo") {
          pushMedia(mediaUrl(part.video_url || part.url), "reference_video");
        } else if (type === "audio_url") {
          pushMedia(mediaUrl(part.audio_url || part.url), "reference_audio");
        } else if (type === "file") {
          pushMedia(mediaUrl(part.file || part.url), "file");
        } else if (type === "link") {
          pushMedia(mediaUrl(part.link || part.url), "link");
        }
      }
    }
    pushMedia(
      mediaUrl(
        obj.first_frame || obj.first_frame_image || obj.first_frame_url || obj.img_url || obj.image_url || obj.image || obj.input_image || obj.input_reference
      ),
      "first_frame"
    );
    pushMedia(
      mediaUrl(obj.last_frame || obj.end_frame || obj.last_frame_image || obj.last_frame_url || obj.last_frame_image_url || obj.end_frame_image),
      "last_frame"
    );
    for (const pair of listMappings) {
      const values = obj[pair[0]];
      if (Array.isArray(values)) {
        for (const val of values) pushMedia(mediaUrl(val), pair[1]);
      } else if (values !== undefined && values !== null && pair[1] === "reference_video") {
        pushMedia(mediaUrl(values), pair[1]);
      }
    }
    pushMedia(mediaUrl(obj.video_url || obj.video || obj.input_video || obj.reference_video || obj.ref_video), "reference_video");
    pushMedia(mediaUrl(obj.audio_url || (typeof obj.audio === "string" ? obj.audio : "") || obj.reference_audio), "reference_audio");
    pushMedia(mediaUrl(obj.file_url || obj.file), "file");
    pushMedia(mediaUrl(obj.link || obj.link_url), "link");
  }
  return media;
}

function buildWan3DashScopeInput(req, extra) {
  const reqInput = copySafeExtraBody(req.input, "360 video input");
  const extraInput = plainObject(extra.input) || {};
  const wanInput = cloneSafePlainObject(reqInput, extraInput);

  if (typeof wanInput.prompt !== "string" || !wanInput.prompt.trim()) {
    let prompt = trimmed(req.prompt) || trimmed(extra.prompt);
    if (!prompt && Array.isArray(req.content)) {
      const texts = [];
      for (const item of req.content) {
        const part = plainObject(item);
        if (part && part.type === "text" && trimmed(part.text)) {
          texts.push(trimmed(part.text));
        }
      }
      prompt = texts.join(" ");
    }
    if (prompt) wanInput.prompt = prompt;
  }

  const negPrompt =
    wanInput.negative_prompt !== undefined ? wanInput.negative_prompt : req.negative_prompt !== undefined ? req.negative_prompt : extra.negative_prompt;
  if (typeof negPrompt === "string" && negPrompt.trim()) {
    wanInput.negative_prompt = negPrompt.trim();
  }
  delete extra.negative_prompt;

  if (wanInput.media !== undefined && !Array.isArray(wanInput.media)) {
    throw new Error("360 Wan3 input.media must be an array");
  }
  if (extra.media !== undefined && !Array.isArray(extra.media)) {
    throw new Error("360 Wan3 extra_body.media must be an array");
  }
  const extractedMedia = extractWan3MediaFromSources([req, reqInput, extra, extraInput]);
  const combinedMedia = [];
  const pushCombined = function (item) {
    const rec = plainObject(item);
    if (!rec) return;
    assertContainerMediaSchemes(rec, 0);
    const url = mediaUrl(rec);
    if (typeof url === "string") assertNoForbiddenMediaScheme(url);
    const type = trimmed(rec.type) || "reference_image";
    for (const existing of combinedMedia) {
      if (existing.type === type && existing.url === (url || rec.url)) return;
    }
    combinedMedia.push(url && rec.url === undefined ? Object.assign({}, rec, { type: type, url: url }) : rec);
  };
  if (Array.isArray(wanInput.media)) {
    for (const item of wanInput.media) pushCombined(item);
  }
  if (Array.isArray(extra.media)) {
    for (const item of extra.media) pushCombined(item);
    delete extra.media;
  }
  for (const item of extractedMedia) pushCombined(item);

  if (combinedMedia.length > 0) {
    wanInput.media = combinedMedia;
  } else if (Array.isArray(wanInput.media)) {
    delete wanInput.media;
  }

  // Strip canonicalized direct video/media aliases from extra so outbound DashScope input.media is authoritative.
  for (const aliasKey of ["video", "video_url", "video_urls", "input_video", "reference_video", "reference_videos", "ref_video", "ref_videos", "content"]) {
    delete extra[aliasKey];
    delete wanInput[aliasKey];
  }

  delete extra.input;
  return wanInput;
}

function gptExplicitSizeTier(value) {
  const s = trimmed(value).toLowerCase();
  if (s === "4k" || s === "3k") return "4K";
  if (s === "2k") return "2K";
  if (s === "1k" || s === "1.5k") return "1K";
  return "";
}

function prepareImageOutbound(ctx, imageProto) {
  const req = plainObject(ctx.requestBody) || {};
  assertContainerMediaSchemes(req, 0);
  const prompt = trimmed(req.prompt);
  if (!prompt) throw new Error("prompt is required");
  const count = resolveImageCount(req);

  const extraBody = copySafeExtraBody(req.extra_body, "360 image");
  let rawRefs = [];
  for (const field of IMAGE_REF_FIELDS) {
    rawRefs = rawRefs.concat(extractImageReferenceList(req[field]));
    rawRefs = rawRefs.concat(extractImageReferenceList(extraBody[field]));
    delete extraBody[field];
  }
  const references = dedupeReferences(rawRefs);

  if (imageProto.editOnly && references.length === 0) {
    throw new Error("360 image edit model requires an input image");
  }
  if (imageProto.family === "gemini" && !imageProto.editOnly && references.length > 0) {
    throw new Error("360 Gemini reference images require an explicit edit model");
  }

  const upstreamModel = trimmed(ctx.upstreamModel || ctx.model);
  const body = {
    model: upstreamModel,
    prompt: prompt,
  };

  if (req.n !== undefined && req.n !== null) body.n = count;
  if (trimmed(req.user)) body.user = trimmed(req.user);

  const extraParamsObj = plainObject(extraBody.parameters);
  if (extraParamsObj && (extraParamsObj.size !== undefined || extraParamsObj.quality !== undefined || extraParamsObj.resolution !== undefined)) {
    throw new Error("360 image extra_body.parameters must not set size/quality/resolution");
  }

  let billingQuality = "2K";
  if (imageProto.family === "gpt") {
    // 360's DALL-E wrapper injects default "url"/"vivid"/"standard" when omitted,
    // which OpenAI gpt-image-* rejects with HTTP 400. Always send explicit "" and normalized quality.
    body.response_format = "";
    body.style = "";
    const extraQuality = extraBody.quality;
    const extraResolution = extraBody.resolution;
    const extraSize = extraBody.size;
    delete extraBody.quality;
    delete extraBody.resolution;
    delete extraBody.size;

    const topRawQuality =
      req.quality !== undefined && req.quality !== null && req.quality !== ""
        ? req.quality
        : req.resolution !== undefined && req.resolution !== null && req.resolution !== ""
          ? req.resolution
          : undefined;
    const extraRawQuality =
      extraQuality !== undefined && extraQuality !== null && extraQuality !== ""
        ? extraQuality
        : extraResolution !== undefined && extraResolution !== null && extraResolution !== ""
          ? extraResolution
          : undefined;
    const topRawSize = req.size !== undefined && req.size !== null && req.size !== "" ? req.size : undefined;
    const extraRawSize = extraSize !== undefined && extraSize !== null && extraSize !== "" ? extraSize : undefined;

    const topSizeTier = gptExplicitSizeTier(topRawSize);
    const extraSizeTier = gptExplicitSizeTier(extraRawSize);
    if (topSizeTier && extraSizeTier && topSizeTier !== extraSizeTier) {
      throw new Error("Conflicting 360 image size between request and extra_body");
    }
    const gptQ = normalizeGptQuality(
      topRawQuality !== undefined ? topRawQuality : extraRawQuality,
      topSizeTier || extraSizeTier || (topRawSize !== undefined ? topRawSize : extraRawSize)
    );
    if (extraRawQuality !== undefined && topRawQuality !== undefined) {
      const extraQ = normalizeGptQuality(extraRawQuality, undefined);
      if (extraQ.billing !== gptQ.billing) {
        throw new Error("Conflicting 360 image quality between request and extra_body");
      }
    }
    if (extraRawSize !== undefined) {
      if (extraSizeTier && topRawQuality !== undefined && extraSizeTier !== gptQ.billing) {
        throw new Error("Conflicting 360 image size/quality between request and extra_body");
      }
      if (topRawSize !== undefined && !topSizeTier && !extraSizeTier) {
        const topNorm = normalizeGptSize({ size: topRawSize });
        const extraNorm = normalizeGptSize({ size: extraRawSize });
        if (topNorm && extraNorm && topNorm !== extraNorm) {
          throw new Error("Conflicting 360 image size between request and extra_body");
        }
      }
    }
    body.quality = gptQ.upstream;
    billingQuality = gptQ.billing;
    const normalizedSize = normalizeGptSize({
      size: topRawSize !== undefined ? topRawSize : extraRawSize,
      aspect_ratio: req.aspect_ratio !== undefined ? req.aspect_ratio : extraBody.aspect_ratio,
      aspectRatio: req.aspectRatio,
      ratio: req.ratio !== undefined ? req.ratio : extraBody.ratio,
    });
    if (normalizedSize) body.size = normalizedSize;
  } else if (imageProto.family === "seedream") {
    if (req.size !== undefined && req.size !== null && req.size !== "") body.size = req.size;
    if (req.quality !== undefined && req.quality !== null) body.quality = req.quality;
    if (req.style !== undefined && req.style !== null) body.style = req.style;
    if (req.response_format !== undefined && req.response_format !== null) body.response_format = req.response_format;

    // 360 doubao-seedream-5.5 reads size from extra_body.size; top-level size is ignored.
    // On all Seedream models, never let outer req.size/req.quality undercut extra_body.size/quality/resolution.
    if (imageProto.isSeedream55) {
      if (body.size !== undefined) {
        if (extraBody.size === undefined || extraBody.size === null || extraBody.size === "") {
          extraBody.size = body.size;
        }
        delete body.size;
      }
    } else if (extraBody.size !== undefined && extraBody.size !== null && extraBody.size !== "") {
      body.size = extraBody.size;
    }
    for (const field of ["output_format", "background"]) {
      if (req[field] !== undefined && extraBody[field] === undefined) {
        extraBody[field] = req[field];
      }
    }
    const finalOutboundSize = extraBody.size !== undefined && extraBody.size !== null && extraBody.size !== "" ? extraBody.size : body.size;
    billingQuality = highestSizeTier([finalOutboundSize, extraBody.quality, extraBody.resolution, body.quality, req.quality, req.resolution]) || "2K";
  } else {
    // Gemini image models on 360: align quality normalization and 1K default with visionular/linkmodel.
    const topQualityTier = normalizeGeminiQualityToken(req.quality);
    const extraQualityTier = normalizeGeminiQualityToken(extraBody.quality);
    const topResTier = classifyGeminiResolutionTier(req.resolution);
    const extraResTier = classifyGeminiResolutionTier(extraBody.resolution);
    const topSizeTier = classifySizeTier(req.size);
    const extraSizeTier = classifySizeTier(extraBody.size);

    const topTiers = [topQualityTier, topResTier, topSizeTier].filter(Boolean);
    const extraTiers = [extraQualityTier, extraResTier, extraSizeTier].filter(Boolean);
    if (extraTiers.length > 0) {
      for (let i = 1; i < extraTiers.length; i++) {
        if (extraTiers[i] !== extraTiers[0]) {
          throw new Error("Conflicting 360 image quality/size/resolution in extra_body");
        }
      }
      for (const topTier of topTiers) {
        if (topTier !== extraTiers[0]) {
          throw new Error("Conflicting 360 image quality/size/resolution between request and extra_body");
        }
      }
    }

    const rawDim =
      req.resolution !== undefined
        ? req.resolution
        : req.aspect_ratio !== undefined
          ? req.aspect_ratio
          : req.aspectRatio !== undefined
            ? req.aspectRatio
            : req.ratio;
    if (req.size !== undefined && req.size !== null && req.size !== "") {
      body.size = topSizeTier ? req.size : normalizeGptSize(req) || req.size;
    } else if (rawDim !== undefined && rawDim !== null && rawDim !== "") {
      const dimTier = classifyGeminiResolutionTier(rawDim);
      const norm = normalizeGptSize(req);
      if (norm) body.size = norm;
      else if (dimTier) body.size = dimTier;
    }
    if (topQualityTier) {
      body.quality = topQualityTier;
    } else if (topResTier) {
      body.quality = topResTier;
    }
    if (req.style !== undefined && req.style !== null) body.style = req.style;
    if (req.response_format !== undefined && req.response_format !== null) body.response_format = req.response_format;

    billingQuality = highestSizeTier([extraQualityTier, extraResTier, extraSizeTier, topQualityTier, topResTier, body.size, req.size]) || "1K";
  }

  if (references.length > 0) {
    if (imageProto.family === "gemini") extraBody.image_urls = references;
    else if (imageProto.family === "gpt") extraBody.images = references;
    else extraBody.image = references.length === 1 ? references[0] : references;
  }
  if (req.mask !== undefined && req.mask !== null) extraBody.mask = req.mask;
  if (Object.keys(extraBody).length > 0) body.extra_body = extraBody;

  const endpoint = references.length > 0 ? "/images/edits" : "/images/generations";
  return {
    endpoint: endpoint,
    body: body,
    action: references.length > 0 ? "image_to_image" : "text_to_image",
    count: count,
    billingQuality: billingQuality,
  };
}

function buildImageSubmitRequest(ctx, imageProto) {
  const prepared = prepareImageOutbound(ctx, imageProto);
  return {
    url: versionedBase(ctx.baseUrl) + prepared.endpoint,
    method: "POST",
    headers: authHeaders(ctx.apiKey),
    body: prepared.body,
    action: prepared.action,
  };
}

function validateVideoModelAxes(axes, model, upstreamModel) {
  const wan3 = isWan3Model(model, upstreamModel);
  const minimaxContract = resolveMinimaxContract(model, upstreamModel);
  if (minimaxContract && axes.duration !== undefined) {
    if (axes.duration < minimaxContract.minDuration || axes.duration > minimaxContract.maxDuration) {
      throw new Error("360 MiniMax video duration must be between " + minimaxContract.minDuration + " and " + minimaxContract.maxDuration);
    }
  }
  if (minimaxContract && axes.resolution !== undefined && !minimaxContract.resolutions.includes(axes.resolution)) {
    throw new Error("Unsupported 360 MiniMax video resolution: " + axes.resolution);
  }
  if (wan3 && axes.duration !== undefined && axes.duration !== -1 && (axes.duration < 2 || axes.duration > 30)) {
    throw new Error("360 Wan3 video duration must be -1 or between 2 and 30");
  }
  if (wan3 && axes.resolution !== undefined && !WAN3_RESOLUTIONS.includes(axes.resolution)) {
    throw new Error("Unsupported 360 Wan3 video resolution: " + axes.resolution);
  }
}

function mediaListHasVideo(list) {
  if (!Array.isArray(list)) return false;
  return list.some(function (item) {
    const rec = plainObject(item);
    if (!rec) return false;
    const t = foldExtraKey(rec.type || "");
    const role = foldExtraKey(rec.role || "");
    if (t === "referencevideo" || t === "video" || t === "videourl" || t === "inputvideo" || role === "referencevideo" || role === "video") {
      return true;
    }
    for (const k of Object.keys(rec)) {
      if (FOLDED_VIDEO_KEYS[foldExtraKey(k)] === true && mediaUrl(rec[k])) {
        return true;
      }
    }
    return false;
  });
}

function contentListHasVideo(list) {
  if (!Array.isArray(list)) return false;
  return list.some(function (item) {
    const part = plainObject(item);
    if (!part) return false;
    const t = foldExtraKey(part.type || "");
    const role = foldExtraKey(part.role || "");
    if (t === "videourl" || t === "video" || t === "referencevideo" || t === "inputvideo" || role === "referencevideo" || role === "video") {
      return true;
    }
    for (const k of Object.keys(part)) {
      if (FOLDED_VIDEO_KEYS[foldExtraKey(k)] === true && mediaUrl(part[k])) {
        return true;
      }
    }
    return false;
  });
}

function containerHasReferenceVideo(container) {
  const obj = plainObject(container);
  if (!obj) return false;
  for (const key of Object.keys(obj)) {
    const fk = foldExtraKey(key);
    const val = obj[key];
    if (FOLDED_VIDEO_KEYS[fk] === true) {
      if (listedUrls(val).length > 0) return true;
    } else if (fk === "media") {
      if (mediaListHasVideo(val)) return true;
    } else if (fk === "content") {
      if (contentListHasVideo(val)) return true;
    }
  }
  return false;
}

function hasWan3ReferenceVideo(req) {
  assertContainerMediaSchemes(req, 0);
  const extra = copySafeExtraBody(req.extra_body, "360 video");
  const reqInput = copySafeExtraBody(req.input, "360 video input");
  const reqParams = copySafeExtraBody(req.parameters, "360 video parameters");
  const extraInput = plainObject(extra.input) || {};
  const extraParams = plainObject(extra.parameters) || {};
  const containers = [req, reqInput, extra, extraInput, reqParams, extraParams];
  for (const c of containers) {
    if (containerHasReferenceVideo(c)) return true;
  }
  return false;
}

function buildVideoSubmitRequest(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  assertContainerMediaSchemes(req, 0);
  const upstreamModel = trimmed(ctx.upstreamModel || ctx.model);
  const wan3 = isWan3Model(ctx.model, upstreamModel);
  const minimaxContract = resolveMinimaxContract(ctx.model, upstreamModel);
  if (!wan3 && !minimaxContract) {
    throw new Error("Unsupported 360 video model: " + String(ctx.model || ""));
  }

  const axes = normalizeVideoBillingAxes(req, wan3);
  validateVideoModelAxes(axes, ctx.model, upstreamModel);

  const extra = copySafeExtraBody(req.extra_body, "360 video");
  const body = { model: upstreamModel };
  let content = [];

  if (req.content !== undefined) {
    if (!Array.isArray(req.content)) throw new Error("360 video content must be an array");
    const allowedContentTypes = wan3 ? ["text", "image_url", "video_url", "audio_url", "file", "link"] : ["text", "image_url", "video_url", "audio_url"];
    for (const item of req.content) {
      const part = plainObject(item);
      if (!part || !allowedContentTypes.includes(String(part.type || ""))) {
        throw new Error("Unsupported 360 video content item");
      }
      if (part.type !== "text") {
        const candidateUrl = mediaUrl(part.image_url || part.video_url || part.audio_url || part.file || part.link || part.url);
        if (candidateUrl) assertNoForbiddenMediaScheme(candidateUrl);
      }
      const next = cloneSafePlainObject(part, null);
      if (!minimaxContract) delete next.role;
      content.push(next);
    }
  } else {
    const wanReqInput = wan3 ? copySafeExtraBody(req.input, "360 video input") : {};
    const wanExtraInput = wan3 ? plainObject(extra.input) || {} : {};
    const effectivePrompt = trimmed(req.prompt) || (wan3 ? trimmed(wanReqInput.prompt || wanExtraInput.prompt) : "");
    if (effectivePrompt) content.push({ type: "text", text: effectivePrompt });
    const firstImg = mediaUrl(req.image_url || req.image || req.first_frame || req.first_frame_image || req.input_reference);
    const lastImg = mediaUrl(req.last_frame || req.end_frame || req.last_frame_image);
    for (const url of [firstImg, lastImg]) {
      if (url) {
        assertNoForbiddenMediaScheme(url);
        content.push({ type: "image_url", image_url: { url: url } });
      }
    }
    const arrayFields = [
      ["reference_images", "image_url"],
      ["ref_images", "image_url"],
      ["reference_videos", "video_url"],
      ["ref_videos", "video_url"],
      ["refVideos", "video_url"],
      ["reference_audios", "audio_url"],
    ];
    for (const pair of arrayFields) {
      const values = req[pair[0]];
      if (Array.isArray(values)) {
        for (const val of values) {
          const url = mediaUrl(val);
          if (url) {
            assertNoForbiddenMediaScheme(url);
            const entry = { type: pair[1] };
            entry[pair[1]] = { url: url };
            content.push(entry);
          }
        }
      }
    }
    if (wan3) {
      const wanArrayFields = [
        ["files", "file"],
        ["file_urls", "file"],
        ["links", "link"],
        ["link_urls", "link"],
      ];
      for (const pair of wanArrayFields) {
        const values = req[pair[0]];
        if (Array.isArray(values)) {
          for (const val of values) {
            const url = mediaUrl(val);
            if (url) {
              assertNoForbiddenMediaScheme(url);
              const entry = { type: pair[1] };
              entry[pair[1]] = { url: url };
              content.push(entry);
            }
          }
        }
      }
      for (const pair of [
        ["file", req.file_url || req.file],
        ["link", req.link || req.link_url],
      ]) {
        const url = mediaUrl(pair[1]);
        if (url) {
          assertNoForbiddenMediaScheme(url);
          const entry = { type: pair[0] };
          entry[pair[0]] = { url: url };
          content.push(entry);
        }
      }
    }
    const singleVideo = mediaUrl(req.video_url || req.video || req.input_video);
    if (singleVideo) {
      assertNoForbiddenMediaScheme(singleVideo);
      content.push({ type: "video_url", video_url: { url: singleVideo } });
    }
    const singleAudio = mediaUrl(req.audio_url || (typeof req.audio === "string" ? req.audio : "") || req.reference_audio);
    if (singleAudio) {
      assertNoForbiddenMediaScheme(singleAudio);
      content.push({ type: "audio_url", audio_url: { url: singleAudio } });
    }
  }

  body.content = content;
  const requestParams = copySafeExtraBody(req.parameters, "360 video parameters");
  const explicitRatio = req.ratio || req.aspect_ratio || requestParams.ratio || requestParams.aspect_ratio;

  if (wan3) {
    const wanDuration = axes.duration !== undefined ? axes.duration : 5;
    const wanResolution = axes.resolution !== undefined ? axes.resolution : "1080P";
    body.duration = wanDuration;
    const wanInput = buildWan3DashScopeInput(req, extra);
    if (Object.keys(wanInput).length > 0) extra.input = wanInput;

    const wanParameters = cloneSafePlainObject(requestParams, plainObject(extra.parameters) || {});
    const wanParamKeys = [
      "duration",
      "duration_seconds",
      "seconds",
      "resolution",
      "size",
      "quality",
      "video_quality",
      "ratio",
      "aspect_ratio",
      "watermark",
      "seed",
      "audio",
      "generate_audio",
      "prompt_extend",
      "enable_prompt_expansion",
      "shot_type",
    ];
    for (const key of wanParamKeys) {
      if (extra[key] !== undefined) {
        if (wanParameters[key] === undefined) wanParameters[key] = extra[key];
        delete extra[key];
      }
    }
    delete extra.parameters;
    delete wanParameters.size;
    delete wanParameters.quality;
    delete wanParameters.video_quality;
    delete wanParameters.seconds;
    delete wanParameters.duration_seconds;
    if (wanParameters.aspect_ratio !== undefined) {
      if (wanParameters.ratio === undefined) wanParameters.ratio = wanParameters.aspect_ratio;
      delete wanParameters.aspect_ratio;
    }
    if (wanParameters.generate_audio !== undefined) {
      if (wanParameters.generate_audio !== null && wanParameters.audio === undefined) {
        wanParameters.audio = wanParameters.generate_audio;
      }
      delete wanParameters.generate_audio;
    }
    if (wanParameters.enable_prompt_expansion !== undefined) {
      if (wanParameters.prompt_extend === undefined) wanParameters.prompt_extend = wanParameters.enable_prompt_expansion;
      delete wanParameters.enable_prompt_expansion;
    }
    wanParameters.duration = wanDuration;
    wanParameters.resolution = wanResolution;
    if (explicitRatio !== undefined) wanParameters.ratio = explicitRatio;
    else if (wanParameters.ratio === undefined && axes.inferredRatio !== undefined) wanParameters.ratio = axes.inferredRatio;
    if (axes.generateAudio !== undefined) wanParameters.audio = axes.generateAudio;
    const promptExtend = req.prompt_extend !== undefined ? req.prompt_extend : req.enable_prompt_expansion;
    if (promptExtend !== undefined) wanParameters.prompt_extend = promptExtend;
    for (const key of ["watermark", "seed", "shot_type"]) {
      if (req[key] !== undefined) wanParameters[key] = req[key];
    }
    if (Object.keys(wanParameters).length > 0) extra.parameters = wanParameters;
  } else {
    delete extra.seconds;
    delete extra.duration_seconds;
    delete extra.size;
    delete extra.quality;
    delete extra.video_quality;
    if (typeof extra.audio === "boolean") delete extra.audio;
    if (plainObject(extra.parameters)) {
      for (const key of ["duration", "duration_seconds", "seconds", "resolution", "size", "quality", "video_quality", "audio", "generate_audio"]) {
        delete extra.parameters[key];
      }
      if (Object.keys(extra.parameters).length === 0) delete extra.parameters;
    }
    if (axes.duration !== undefined) extra.duration = axes.duration;
    if (explicitRatio !== undefined) extra.ratio = explicitRatio;
    if (axes.resolution !== undefined) extra.resolution = axes.resolution;
    if (axes.generateAudio !== undefined) extra.generate_audio = axes.generateAudio;
    for (const key of ["watermark", "seed"]) {
      if (req[key] !== undefined) extra[key] = req[key];
    }

    const media = classifyMinimaxMedia(req, extra);
    if (media) {
      let promptText = trimmed(req.prompt);
      if (!promptText) {
        const texts = [];
        for (const item of content) {
          if (item.type === "text" && trimmed(item.text)) texts.push(trimmed(item.text));
        }
        promptText = texts.join(" ");
      }
      const nextContent = [];
      if (promptText) nextContent.push({ type: "text", text: promptText });
      for (const url of media.videos) nextContent.push({ type: "video_url", video_url: { url: url } });
      for (const url of media.audios) nextContent.push({ type: "audio_url", audio_url: { url: url } });
      for (const url of media.images) nextContent.push({ type: "image_url", image_url: { url: url } });
      body.content = nextContent;
      if (media.mode === "frame") {
        delete extra.role;
        extra.ratio = "adaptive";
      } else {
        extra.role = "reference";
        extra.ratio = resolveMinimaxReferenceRatio(req, extra);
      }
    }
  }

  body.extra_body = extra;
  if (typeof req.user === "string" && req.user.trim()) body.user = req.user.trim();

  const hasMedia =
    body.content.some(function (item) {
      return item.type !== "text";
    }) || Boolean(wan3 && plainObject(extra.input) && Array.isArray(extra.input.media) && extra.input.media.length > 0);
  return {
    url: versionedBase(ctx.baseUrl) + "/videos/async_generations",
    method: "POST",
    headers: authHeaders(ctx.apiKey),
    body: body,
    action: hasMedia ? "image_to_video" : "text_to_video",
  };
}

export function buildSubmitRequest(ctx) {
  const imageProto = resolveImageProtocol(ctx.model, ctx.upstreamModel);
  if (imageProto) return buildImageSubmitRequest(ctx, imageProto);
  return buildVideoSubmitRequest(ctx);
}

export function parseSubmitResponse(ctx, resp) {
  const body = plainObject(resp && resp.body) || {};
  if (isImageModel(ctx.model, ctx.upstreamModel)) {
    const errObj = plainObject(body.error);
    if (errObj && trimmed(errObj.message)) {
      throw new Error(trimmed(errObj.message));
    }
    const entries = collectValidImageEntries(body);
    if (entries.length === 0) {
      throw new Error("Qihoo 360 image response contained no valid images");
    }
    const firstUrl = trimmed(entries[0].url);
    const taskId = trimmed(ctx.publicTaskId) || "qihu360_img_" + utils.uuid();
    const taskData = {
      created: Number(body.created) || Math.floor(Date.now() / 1000),
      data: entries,
    };
    if (plainObject(body.usage)) taskData.usage = body.usage;
    return {
      taskId: taskId,
      taskData: taskData,
      immediate: {
        status: "SUCCESS",
        progress: "100%",
        url: firstUrl,
      },
    };
  }

  const data = plainObject(body.data) || {};
  const errObj = plainObject(body.error);
  if (errObj && trimmed(errObj.message)) {
    throw new Error(trimmed(errObj.message));
  }
  const taskId = trimmed(data.id || body.id || data.task_id || body.task_id);
  if (!taskId) {
    throw new Error(trimmed(body.message || data.failure_reason) || "Qihoo 360 video response missing task id");
  }
  const state = { media: "video" };
  const submitReq = plainObject(ctx && ctx.requestBody) || {};
  if (isWan3Model(ctx && ctx.model, ctx && ctx.upstreamModel) && hasWan3ReferenceVideo(submitReq)) {
    state.hasReferenceVideo = true;
  }
  return {
    taskId: taskId,
    taskData: body,
    state: state,
  };
}

export function buildQueryRequest(ctx) {
  return {
    url: versionedBase(ctx.baseUrl) + "/videos/async_generations/" + encodeURIComponent(trimmed(ctx.taskId)),
    method: "GET",
    headers: authHeaders(ctx.apiKey),
  };
}

function parseExtraData(raw) {
  if (typeof raw === "string") {
    const s = raw.trim();
    if (!s) return null;
    try {
      return plainObject(JSON.parse(s));
    } catch (e) {
      return null;
    }
  }
  return plainObject(raw);
}

function extractVideoUrl(payload) {
  const envelope = plainObject(payload) || {};
  const task = plainObject(envelope.data) || envelope;
  const output = plainObject(task.output) || {};
  const candidates = [envelope.result_url, task.url, task.video_url, output.video_url, envelope.url, envelope.video_url];
  for (const cand of candidates) {
    const s = trimmed(cand);
    if (/^https?:\/\/\S+$/i.test(s)) return s;
  }
  return "";
}

export function parseTaskResult(_ctx, body) {
  const envelope = plainObject(body) || {};
  const task = plainObject(envelope.data) || envelope;
  const status = trimmed(task.status || envelope.status).toLowerCase();
  const failure = trimmed(task.failure_reason || (plainObject(envelope.error) ? envelope.error.message : ""));
  const url = extractVideoUrl(envelope);

  if (status === "cancelled" || status === "canceled" || status === "failed" || status === "failure" || status === "error" || status === "expired") {
    return { status: "FAILURE", reason: failure || "Qihoo 360 video task failed" };
  }
  if (status === "success" || status === "succeeded" || status === "completed") {
    if (url) {
      return { status: "SUCCESS", progress: "100%", url: url };
    }
    if (failure) {
      return { status: "FAILURE", reason: failure };
    }
    return { status: "UNKNOWN", reason: "upstream reported success without output url" };
  }
  if (failure) {
    return { status: "FAILURE", reason: failure };
  }
  if (status === "pending" || status === "queued" || status === "submitted") {
    return { status: "QUEUED" };
  }
  if (status === "processing" || status === "running" || status === "in_progress") {
    const res = { status: "IN_PROGRESS" };
    if (typeof task.progress === "number" && task.progress > 0 && task.progress < 100) {
      res.progress = Math.floor(task.progress) + "%";
    }
    return res;
  }
  return { status: "UNKNOWN", reason: "unrecognized status: " + status };
}

export function extractUsage(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  const imageProto = resolveImageProtocol(ctx.model, ctx.upstreamModel);
  if (imageProto) {
    const prepared = prepareImageOutbound(ctx, imageProto);
    return { image_count: prepared.count, quality: prepared.billingQuality };
  }

  const wan3 = isWan3Model(ctx.model, ctx.upstreamModel);
  assertContainerMediaSchemes(req, 0);
  const axes = normalizeVideoBillingAxes(req, wan3);
  validateVideoModelAxes(axes, ctx.model, ctx.upstreamModel);
  const minimaxContract = resolveMinimaxContract(ctx.model, ctx.upstreamModel);
  const defaultDuration = minimaxContract ? minimaxContract.defaultDuration : 5;
  const defaultResolution = minimaxContract ? minimaxContract.defaultResolution : "1080P";
  let seconds = axes.duration !== undefined ? axes.duration : defaultDuration;
  if (wan3 && (axes.duration === -1 || hasWan3ReferenceVideo(req))) {
    seconds = MAX_VIDEO_SECONDS;
  }
  return {
    seconds: seconds,
    resolution: axes.resolution !== undefined ? axes.resolution : defaultResolution,
  };
}

const MAX_SETTLE_VIDEO_SECONDS = 3600;

export function extractUsageOnComplete(task, _taskResult, body) {
  const payload = plainObject(body) || {};
  const modelName = trimmed(task && (task.upstreamModel || task.model));
  const dataObj = plainObject(payload.data);
  const wan3 = isWan3Model(task && task.model, modelName);
  const minimax = resolveMinimaxContract(task && task.model, modelName);
  // Both image and video queries can return data.url. Only infer the
  // protocol from the payload for legacy tasks without a known model.
  const hasImageData = Array.isArray(payload.data) || Boolean(dataObj && (trimmed(dataObj.url) || trimmed(dataObj.b64_json)));
  if (isImageModel(task && task.model, modelName) || (!wan3 && !minimax && hasImageData)) {
    const delivered = countDeliveredImages(payload);
    if (delivered <= 0 || delivered > MAX_IMAGES) return {};
    return { image_count: delivered };
  }

  const data = dataObj || payload;
  const nestedExtra = dataObj && parseExtraData(dataObj.extra_data);
  const rootExtra = parseExtraData(payload.extra_data);
  const extraData = nestedExtra || rootExtra || {};
  const rootUsage = plainObject(payload.usage);
  const nestedUsage = dataObj && plainObject(dataObj.usage);
  const facts = {};

  if (wan3) {
    const sources = [nestedExtra, rootExtra, dataObj, rootUsage, nestedUsage, payload].filter(Boolean);
    const input = sources.find((source) => source.input_video_duration != null && source.input_video_duration !== "");
    const output = sources.find((source) => source.output_video_duration != null && source.output_video_duration !== "");
    const rawInput = input && input.input_video_duration;
    const durationSource = [dataObj, nestedExtra, rootExtra, rootUsage, nestedUsage, payload].find(
      (source) => source && source.duration != null && source.duration !== "",
    );
    let outputRaw = output ? output.output_video_duration : durationSource && durationSource.duration;
    if (outputRaw == null || outputRaw === "") {
      const durationSecondsSource = [dataObj, nestedExtra, rootExtra, rootUsage, nestedUsage, payload].find(function (source) {
        return source && source.duration_seconds != null && source.duration_seconds !== "";
      });
      if (durationSecondsSource) outputRaw = durationSecondsSource.duration_seconds;
    }
    const taskState = plainObject(task && task.state) || {};
    const taskReq = plainObject(task && task.requestBody);
    const hasRefVideo = taskState.hasReferenceVideo === true || Boolean(taskReq && hasWan3ReferenceVideo(taskReq));
    const inputMissing = rawInput == null || rawInput === "";
    // Reference video keeps the MAX reservation unless both durations are present.
    // Other wan3 tasks settle from output duration when input duration is absent.
    if (!inputMissing && outputRaw != null && outputRaw !== "") {
      const inputSec = parseNonNegativeNumber(rawInput);
      const outputSec = parseNonNegativeNumber(outputRaw);
      if (inputSec !== null && outputSec !== null && (!hasRefVideo || outputSec > 0)) {
        const total = inputSec + outputSec;
        if (total > 0 && total <= MAX_SETTLE_VIDEO_SECONDS) facts.seconds = total;
      }
    } else if (!hasRefVideo && inputMissing && outputRaw != null && outputRaw !== "") {
      const outputSec = parseNonNegativeNumber(outputRaw);
      if (outputSec !== null && outputSec > 0 && outputSec <= MAX_SETTLE_VIDEO_SECONDS) facts.seconds = outputSec;
    }
    if (hasRefVideo && facts.seconds === undefined) return {};
  } else {
    const duration = parsePositiveNumber(data.duration) || parsePositiveNumber(extraData.output_video_duration) || parsePositiveNumber(extraData.duration);
    if (duration !== null && duration <= MAX_VIDEO_SECONDS) {
      facts.seconds = duration;
    }
  }
  // A reservation is an estimate, not an instruction to change a vendor's
  // output. Override it only with consistent, model-supported measurements.
  const supported = wan3 ? WAN3_RESOLUTIONS : minimax ? minimax.resolutions : VIDEO_RESOLUTIONS;
  let measured;
  for (const source of [dataObj, payload, nestedExtra, rootExtra, nestedUsage, rootUsage]) {
    if (!source) continue;
    for (const key of ["resolution", "SR", "sr"]) {
      const value = source[key];
      if (value == null || value === "") continue;
      let label;
      if (key === "resolution") {
        if (typeof value !== "string") return facts;
        label = value.trim().toUpperCase();
      } else {
        const sr = parsePositiveNumber(value);
        if (sr === null || !Number.isInteger(sr)) return facts;
        label = String(sr) + "P";
      }
      if (!supported.includes(label) || (measured && measured !== label)) return facts;
      measured = label;
    }
  }
  if (measured) facts.resolution = measured;
  return facts;
}

export function listArtifacts(task) {
  if (!task || task.status !== "SUCCESS") return [];
  const url = extractVideoUrl(task.data);
  if (!url) return [];
  return [{ key: "video", type: "video", mimeType: "video/mp4" }];
}

export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video") throw new Error("artifact_not_found");
  const url = extractVideoUrl(ctx.data != null ? ctx.data : ctx.task && ctx.task.data);
  if (!url) throw new Error("video artifact is unavailable");
  return {
    url: url,
    method: (ctx.clientRequest && ctx.clientRequest.method) || "GET",
    credentialless: true,
  };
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
          if (isProtoPollutionKey(name)) continue;
          if (fields[name].length > 1) throw new Error(name + " must be provided once");
          Object.defineProperty(req, name, {
            value: fields[name][0],
            writable: true,
            enumerable: true,
            configurable: true,
          });
        }
        if (req.n !== undefined) {
          if (typeof req.n === "string" && req.n.trim() === "") delete req.n;
          else req.n = Number(req.n);
        }
        parseMultipartJsonObjectField(req, "extra_body", "360 image extra_body");
        for (const file of ctx.body.files || []) {
          if (!/^image(\[\d*\])?$|^mask$/.test(file.field)) {
            throw new Error(file.field + " is not supported");
          }
          const mimeType = trimmed(file.mimeType).toLowerCase();
          const refObj = {
            __fileRef: file.ref,
            encoding: "dataUrl",
            mimeType: /^image\/[a-z0-9.+-]+$/.test(mimeType) ? mimeType : "image/png",
            maxBytes: MAX_INPUT_IMAGE_BYTES,
          };
          if (file.field === "mask") {
            req.mask = refObj;
          } else {
            uploads.push(refObj);
          }
        }
      } else {
        throw new Error("JSON or multipart body required");
      }

      if (req.stream !== undefined && req.stream !== null && req.stream !== false && req.stream !== "false") {
        throw new Error("stream is not supported for this model");
      }
      const prompt = trimmed(req.prompt);
      if (!prompt) throw new Error("prompt is required");
      const count = resolveImageCount(req);

      const extraBody = copySafeExtraBody(req.extra_body, "360 image");
      let refs = [];
      for (const field of IMAGE_REF_FIELDS) {
        refs = refs.concat(extractImageReferenceList(req[field]));
        refs = refs.concat(extractImageReferenceList(extraBody[field]));
        delete extraBody[field];
      }
      refs = dedupeReferences(refs.concat(uploads));

      if (ctx.operation === "edit" && refs.length === 0) {
        throw new Error("image is required");
      }

      const requestBody = cloneSafePlainObject(req, {
        model: model,
        prompt: prompt,
        n: count,
      });
      for (const field of IMAGE_REF_FIELDS) delete requestBody[field];
      if (refs.length > 0) requestBody.images = refs;
      if (Object.keys(extraBody).length > 0) requestBody.extra_body = extraBody;
      else delete requestBody.extra_body;

      const imageProto = resolveImageProtocol(model, ctx.upstreamModel);
      if (imageProto) {
        prepareImageOutbound({ model: model, upstreamModel: ctx.upstreamModel, requestBody: requestBody }, imageProto);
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
  openai_video: {
    decodeRequest: function (ctx) {
      const model = trimmed(ctx.model);
      if (!model) throw new Error("model is required");
      let req = {};
      if (ctx.body && ctx.body.kind === "json") {
        req = plainObject(ctx.body.value);
        if (!req) throw new Error("request body must be an object");
      } else if (ctx.body && ctx.body.kind === "multipart") {
        const fields = ctx.body.fields || {};
        for (const name of Object.keys(fields)) {
          if (isProtoPollutionKey(name)) continue;
          if (fields[name].length > 1) throw new Error(name + " must be provided once");
          Object.defineProperty(req, name, {
            value: fields[name][0],
            writable: true,
            enumerable: true,
            configurable: true,
          });
        }
        for (const boolKey of ["generate_audio", "prompt_extend", "enable_prompt_expansion", "watermark"]) {
          if (req[boolKey] === undefined) continue;
          const lower = trimmed(String(req[boolKey])).toLowerCase();
          if (lower === "") delete req[boolKey];
          else if (lower === "true") req[boolKey] = true;
          else if (lower === "false") req[boolKey] = false;
          else throw new Error("Invalid 360 video boolean flag: " + boolKey);
        }
        if (typeof req.audio === "string") {
          const lowerAudio = req.audio.trim().toLowerCase();
          if (lowerAudio === "") delete req.audio;
          else if (lowerAudio === "true") req.audio = true;
          else if (lowerAudio === "false") req.audio = false;
        }
        if (req.seed !== undefined) {
          if (typeof req.seed === "string" && req.seed.trim() === "") delete req.seed;
          else {
            const parsedSeed = Number(req.seed);
            if (!Number.isFinite(parsedSeed)) throw new Error("seed must be a valid number");
            req.seed = parsedSeed;
          }
        }
        parseMultipartJsonObjectField(req, "extra_body", "360 video extra_body");
        parseMultipartJsonObjectField(req, "input", "360 video input");
        parseMultipartJsonObjectField(req, "parameters", "360 video parameters");
        for (const file of ctx.body.files || []) {
          if (file.field === "input_reference" || file.field === "image") {
            const mimeType = trimmed(file.mimeType).toLowerCase();
            req.image = {
              __fileRef: file.ref,
              encoding: "dataUrl",
              mimeType: /^image\/[a-z0-9.+-]+$/.test(mimeType) ? mimeType : "image/png",
              maxBytes: MAX_INPUT_IMAGE_BYTES,
            };
          } else {
            throw new Error(file.field + " is not supported");
          }
        }
      } else {
        throw new Error("JSON or multipart body required");
      }

      const wan3 = isWan3Model(model, ctx.upstreamModel);
      const requestBody = cloneSafePlainObject(req, { model: model });
      assertContainerMediaSchemes(requestBody, 0);
      const axes = normalizeVideoBillingAxes(requestBody, wan3);
      validateVideoModelAxes(axes, model, ctx.upstreamModel);
      const reqInput = wan3 ? copySafeExtraBody(requestBody.input, "360 video input") : null;
      const reqExtra = copySafeExtraBody(requestBody.extra_body, "360 video");
      const extraInput = wan3 ? plainObject(reqExtra.input) : null;
      const hasPrompt =
        Boolean(trimmed(req.prompt)) ||
        (Array.isArray(req.content) && req.content.length > 0) ||
        Boolean(wan3 && (trimmed(reqInput && reqInput.prompt) || trimmed(extraInput && extraInput.prompt)));
      const hasWan3Media =
        wan3 &&
        (extractWan3MediaFromSources([requestBody, reqInput || {}, reqExtra, extraInput || {}]).length > 0 ||
          (Array.isArray(reqInput && reqInput.media) && reqInput.media.length > 0) ||
          (Array.isArray(extraInput && extraInput.media) && extraInput.media.length > 0) ||
          (Array.isArray(reqExtra.media) && reqExtra.media.length > 0));
      if (!hasPrompt && !hasWan3Media) throw new Error("prompt is required");
      return {
        kind: "submit",
        model: model,
        action: hasWan3Media ? "image_to_video" : "text_to_video",
        requestBody: requestBody,
      };
    },
    render: function (_ctx, task) {
      const statuses = {
        NOT_START: "queued",
        SUBMITTED: "queued",
        QUEUED: "queued",
        IN_PROGRESS: "in_progress",
        SUCCESS: "completed",
        FAILURE: "failed",
      };
      const output = {
        id: task.task_id,
        object: "video",
        model: (task.properties && task.properties.origin_model_name) || "",
        status: statuses[task.status] || "unknown",
        progress: Number(String(task.progress || "0").replace("%", "")) || 0,
        created_at: Number(task.created_at || 0),
      };
      const completedAt = Number(task.finished_at || task.updated_at || 0);
      if (completedAt > 0) output.completed_at = completedAt;
      if (task.status === "FAILURE") {
        output.error = { code: "video_generation_failed", message: task.fail_reason || "The video generation task failed." };
      }
      return output;
    },
  },
};
