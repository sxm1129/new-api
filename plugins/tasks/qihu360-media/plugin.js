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

const PROTECTED_EXTRA_FIELDS = {
  model: true,
  provider: true,
  qihu360_provider_policy: true,
  api_key: true,
  apikey: true,
  api_base: true,
  apibase: true,
  authorization: true,
  headers: true,
  base_url: true,
  baseurl: true,
  endpoint: true,
  extra_body: true,
  isnativepassthrough: true,
  n: true,
  max_images: true,
  sequential_image_generation: true,
  sequential_image_generation_options: true,
  layer_decomposition: true,
  layer_decomposition_options: true,
  __proto__: true,
  constructor: true,
  prototype: true,
};

const REJECTED_EXTRA_COUNT_FIELDS = {
  n: true,
  max_images: true,
  sequential_image_generation: true,
  sequential_image_generation_options: true,
  layer_decomposition: true,
  layer_decomposition_options: true,
};

const FRAME_FIELDS = ["image", "image_url", "image_base64", "first_frame", "first_frame_image", "first_frame_url", "input_image", "input_reference"];
const LAST_FIELDS = ["last_frame", "last_frame_image", "last_frame_url", "last_frame_image_url", "end_frame", "end_frame_image"];
const REFERENCE_FIELDS = ["reference_images", "ref_images", "images"];
const VIDEO_FIELDS = ["video", "video_url", "input_video", "reference_videos", "ref_videos"];
const AUDIO_FIELDS = ["audio_url", "reference_audio", "reference_audios"];

const REFERENCE_RATIOS = ["adaptive", "21:9", "16:9", "4:3", "1:1", "3:4", "9:16"];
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

function copySafeExtraBody(value, label) {
  if (value === undefined || value === null) return {};
  const obj = plainObject(value);
  if (!obj) throw new Error(label + " extra_body must be an object");
  const out = {};
  for (const key of Object.keys(obj)) {
    const lower = key.toLowerCase();
    if (Object.prototype.hasOwnProperty.call(REJECTED_EXTRA_COUNT_FIELDS, lower)) {
      throw new Error(label + " extra_body must not contain '" + key + "'");
    }
    if (!Object.prototype.hasOwnProperty.call(PROTECTED_EXTRA_FIELDS, lower)) {
      out[key] = obj[key];
    }
  }
  return out;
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
    if (/^(?:javascript|asset):/i.test(str)) throw new Error("Unsupported image reference scheme");
    out.push(str);
  }
  return out;
}

function dedupeReferences(list) {
  const seen = {};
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
  const parsed = Number(req.n);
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

function mediaUrl(value) {
  if (isFileRefObject(value)) return value;
  if (typeof value === "string") {
    const s = value.trim();
    return s || "";
  }
  const obj = plainObject(value);
  if (!obj) return "";
  return mediaUrl(obj.url || obj.image_url || obj.video_url || obj.audio_url || obj.file || obj.link);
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
  const seen = {};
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
  if (/^(?:asset|javascript):/i.test(url)) {
    throw new Error("Unsupported media URL scheme: asset:// and javascript: are rejected by Qihoo 360");
  }
}

function isAllowedMediaUrl(url, kind) {
  if (!url) return false;
  if (isFileRefObject(url)) return kind === "image";
  if (typeof url !== "string") return false;
  if (/^(?:asset|javascript):/i.test(url)) return false;
  if (/^https?:\/\//i.test(url)) return true;
  if (kind === "image") {
    return /^data:image\//i.test(url) || /^[A-Za-z0-9+/=\r\n]+$/.test(url);
  }
  if (kind === "video") return /^data:video\//i.test(url);
  if (kind === "audio") return /^data:audio\//i.test(url);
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

function normalizeVideoBillingAxes(req) {
  const extra = req.extra_body === undefined || req.extra_body === null ? {} : plainObject(req.extra_body);
  if (!extra) throw new Error("360 video extra_body must be an object");
  const parameters = plainObject(req.parameters) || {};
  const extraParams = plainObject(extra.parameters) || {};

  const rawDurations = [req.duration_seconds, req.duration, req.seconds, parameters.duration, extra.duration, extraParams.duration].filter(function (v) {
    return v !== undefined && v !== null && v !== "";
  });
  let duration;
  if (rawDurations.length > 0) {
    const parsed = [];
    for (const val of rawDurations) {
      if (typeof val !== "number" && typeof val !== "string") {
        throw new Error("360 video duration must be positive");
      }
      const n = parsePositiveNumber(val);
      if (n === null || n > MAX_VIDEO_SECONDS) {
        throw new Error("360 video duration must be between 1 and " + MAX_VIDEO_SECONDS);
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
    extra.resolution,
    extraParams.resolution,
    extraParams.size,
    extraParams.quality,
  ].filter(function (v) {
    return v !== undefined && v !== null && v !== "";
  });
  let resolution;
  if (rawResolutions.length > 0) {
    const parsed = [];
    for (const val of rawResolutions) {
      if (typeof val !== "string" || !val.trim()) throw new Error("Invalid 360 video resolution");
      const upper = val.trim().toUpperCase();
      if (!VIDEO_RESOLUTIONS.includes(upper)) throw new Error("Unsupported 360 video resolution: " + upper);
      parsed.push(upper);
    }
    for (let i = 1; i < parsed.length; i++) {
      if (parsed[i] !== parsed[0]) throw new Error("Conflicting 360 video resolution");
    }
    resolution = parsed[0];
  }

  const rawAudio = [
    typeof req.audio === "boolean" ? req.audio : undefined,
    req.generate_audio,
    plainObject(req.metadata) ? req.metadata.generate_audio : undefined,
    parameters.generate_audio,
    parameters.audio,
    extra.generate_audio,
    extra.audio,
    extraParams.generate_audio,
    extraParams.audio,
  ].filter(function (v) {
    return v !== undefined;
  });
  let generateAudio;
  if (rawAudio.length > 0) {
    for (const val of rawAudio) {
      if (typeof val !== "boolean") throw new Error("Invalid 360 video audio flag");
      if (val !== rawAudio[0]) throw new Error("Conflicting 360 video audio flag");
    }
    generateAudio = rawAudio[0];
  }

  return { duration: duration, resolution: resolution, generateAudio: generateAudio };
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

function buildWan3DashScopeInput(req, extra) {
  const reqInput = plainObject(req.input) || {};
  const extraInput = plainObject(extra.input) || {};
  const wanInput = Object.assign({}, reqInput, extraInput);

  if (typeof wanInput.prompt !== "string" || !wanInput.prompt.trim()) {
    let prompt = trimmed(req.prompt);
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

  const negPrompt = wanInput.negative_prompt !== undefined ? wanInput.negative_prompt : req.negative_prompt !== undefined ? req.negative_prompt : extra.negative_prompt;
  if (typeof negPrompt === "string" && negPrompt.trim()) {
    wanInput.negative_prompt = negPrompt.trim();
  }
  delete extra.negative_prompt;

  if (Array.isArray(wanInput.media)) {
    for (const item of wanInput.media) {
      const rec = plainObject(item);
      if (rec && typeof rec.url === "string") assertNoForbiddenMediaScheme(rec.url.trim());
    }
  } else {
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

    if (Array.isArray(req.content)) {
      for (const item of req.content) {
        const part = plainObject(item);
        if (!part) continue;
        const type = String(part.type || "");
        if (type === "image_url") {
          pushMedia(mediaUrl(part.image_url || part.url), normalizeImageRole(part.role, "reference_image"));
        } else if (type === "video_url") {
          pushMedia(mediaUrl(part.video_url || part.url), "reference_video");
        } else if (type === "audio_url") {
          pushMedia(mediaUrl(part.audio_url || part.url), "reference_audio");
        } else if (type === "file") {
          pushMedia(mediaUrl(part.file || part.url), "file");
        } else if (type === "link") {
          pushMedia(mediaUrl(part.link || part.url), "link");
        }
      }
    } else {
      pushMedia(mediaUrl(req.first_frame || req.first_frame_image || req.image_url || req.image || req.input_reference), "first_frame");
      pushMedia(mediaUrl(req.last_frame || req.end_frame || req.last_frame_image), "last_frame");
      const listMappings = [
        ["reference_images", "reference_image"],
        ["ref_images", "reference_image"],
        ["reference_videos", "reference_video"],
        ["ref_videos", "reference_video"],
        ["reference_audios", "reference_audio"],
        ["files", "file"],
        ["file_urls", "file"],
        ["links", "link"],
        ["link_urls", "link"],
      ];
      for (const pair of listMappings) {
        const values = req[pair[0]];
        if (Array.isArray(values)) {
          for (const val of values) pushMedia(mediaUrl(val), pair[1]);
        }
      }
      pushMedia(mediaUrl(req.video_url || req.video || req.input_video), "reference_video");
      pushMedia(mediaUrl(req.audio_url || (typeof req.audio === "string" ? req.audio : "") || req.reference_audio), "reference_audio");
      pushMedia(mediaUrl(req.file_url || req.file), "file");
      pushMedia(mediaUrl(req.link || req.link_url), "link");
    }
    if (media.length > 0) {
      wanInput.media = media;
    }
  }

  delete extra.input;
  return wanInput;
}

function prepareImageOutbound(ctx, imageProto) {
  const req = plainObject(ctx.requestBody) || {};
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

  let billingQuality = "2K";
  if (imageProto.family === "gpt") {
    // 360's DALL-E wrapper injects default "url"/"vivid"/"standard" when omitted,
    // which OpenAI gpt-image-* rejects with HTTP 400. Always send explicit "" and normalized quality.
    body.response_format = "";
    body.style = "";
    const rawQuality =
      req.quality !== undefined && req.quality !== null && req.quality !== ""
        ? req.quality
        : req.resolution !== undefined && req.resolution !== null && req.resolution !== ""
          ? req.resolution
          : extraBody.quality !== undefined && extraBody.quality !== null && extraBody.quality !== ""
            ? extraBody.quality
            : extraBody.resolution;
    delete extraBody.quality;
    delete extraBody.resolution;
    const gptQ = normalizeGptQuality(rawQuality, req.size !== undefined ? req.size : extraBody.size);
    body.quality = gptQ.upstream;
    billingQuality = gptQ.billing;
    const normalizedSize = normalizeGptSize(req);
    if (normalizedSize) body.size = normalizedSize;
  } else if (imageProto.family === "seedream") {
    if (req.size !== undefined && req.size !== null && req.size !== "") body.size = req.size;
    if (req.quality !== undefined && req.quality !== null) body.quality = req.quality;
    if (req.style !== undefined && req.style !== null) body.style = req.style;
    if (req.response_format !== undefined && req.response_format !== null) body.response_format = req.response_format;

    // 360 doubao-seedream-5.5 reads size from extra_body.size; top-level size is ignored.
    // On all Seedream models, never let outer req.size/req.quality undercut extra_body.size.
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
    const finalOutboundSize =
      extraBody.size !== undefined && extraBody.size !== null && extraBody.size !== "" ? extraBody.size : body.size;
    billingQuality = classifySizeTier(finalOutboundSize) || "2K";
  } else {
    // Gemini image models on 360: normalize aspect_ratio / resolution consistently with DolphinLitePark.
    const topTiers = [classifySizeTier(req.quality), classifySizeTier(req.resolution), classifySizeTier(req.size)].filter(Boolean);
    const extraTiers = [classifySizeTier(extraBody.quality), classifySizeTier(extraBody.resolution), classifySizeTier(extraBody.size)].filter(Boolean);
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

    const rawDim = req.resolution !== undefined ? req.resolution : req.aspect_ratio !== undefined ? req.aspect_ratio : req.aspectRatio !== undefined ? req.aspectRatio : req.ratio;
    if (req.size !== undefined && req.size !== null && req.size !== "") {
      const sizeTier = classifySizeTier(req.size);
      body.size = sizeTier ? req.size : normalizeGptSize(req) || req.size;
    } else if (rawDim !== undefined && rawDim !== null && rawDim !== "") {
      const dimTier = classifySizeTier(rawDim);
      const norm = normalizeGptSize(req);
      if (norm) body.size = norm;
      else if (dimTier) body.size = dimTier;
    }
    if (req.quality !== undefined && req.quality !== null && req.quality !== "") {
      body.quality = req.quality;
    } else if (req.resolution !== undefined && req.resolution !== null && req.resolution !== "" && classifySizeTier(req.resolution)) {
      body.quality = classifySizeTier(req.resolution);
    }
    if (req.style !== undefined && req.style !== null) body.style = req.style;
    if (req.response_format !== undefined && req.response_format !== null) body.response_format = req.response_format;

    billingQuality =
      highestSizeTier([
        extraBody.quality,
        extraBody.resolution,
        extraBody.size,
        body.quality,
        body.size,
        req.quality,
        req.resolution,
        req.size,
      ]) || "2K";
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
  if (wan3 && axes.duration !== undefined && (axes.duration < 2 || axes.duration > 30)) {
    throw new Error("360 Wan3 video duration must be between 2 and 30");
  }
  if (wan3 && axes.resolution !== undefined && !["480P", "720P", "1080P"].includes(axes.resolution)) {
    throw new Error("Unsupported 360 Wan3 video resolution: " + axes.resolution);
  }
}

function hasWan3ReferenceVideo(req) {
  const extra = copySafeExtraBody(req.extra_body, "360 video");
  const wanInput = buildWan3DashScopeInput(req, extra);
  if (!Array.isArray(wanInput.media)) return false;
  return wanInput.media.some(function (item) {
    const rec = plainObject(item);
    const t = trimmed(rec && rec.type).toLowerCase();
    return t === "reference_video" || t === "video";
  });
}

function buildVideoSubmitRequest(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  const upstreamModel = trimmed(ctx.upstreamModel || ctx.model);
  const wan3 = isWan3Model(ctx.model, upstreamModel);
  const minimaxContract = resolveMinimaxContract(ctx.model, upstreamModel);
  if (!wan3 && !minimaxContract) {
    throw new Error("Unsupported 360 video model: " + String(ctx.model || ""));
  }

  const axes = normalizeVideoBillingAxes(req);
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
      const next = Object.assign({}, part);
      if (!minimaxContract) delete next.role;
      content.push(next);
    }
  } else {
    if (trimmed(req.prompt)) content.push({ type: "text", text: trimmed(req.prompt) });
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
  const requestParams = plainObject(req.parameters) || {};
  const effectiveRatio = req.ratio || req.aspect_ratio || requestParams.ratio || requestParams.aspect_ratio;

  if (wan3) {
    if (axes.duration !== undefined) body.duration = axes.duration;
    const wanInput = buildWan3DashScopeInput(req, extra);
    if (Object.keys(wanInput).length > 0) extra.input = wanInput;

    const wanParameters = Object.assign({}, requestParams, plainObject(extra.parameters) || {});
    const wanParamKeys = [
      "duration",
      "resolution",
      "size",
      "quality",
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
    if (wanParameters.aspect_ratio !== undefined) {
      if (wanParameters.ratio === undefined) wanParameters.ratio = wanParameters.aspect_ratio;
      delete wanParameters.aspect_ratio;
    }
    if (wanParameters.generate_audio !== undefined) {
      if (wanParameters.audio === undefined) wanParameters.audio = wanParameters.generate_audio;
      delete wanParameters.generate_audio;
    }
    if (wanParameters.enable_prompt_expansion !== undefined) {
      if (wanParameters.prompt_extend === undefined) wanParameters.prompt_extend = wanParameters.enable_prompt_expansion;
      delete wanParameters.enable_prompt_expansion;
    }
    if (axes.duration !== undefined) wanParameters.duration = axes.duration;
    if (axes.resolution !== undefined) {
      wanParameters.resolution = axes.resolution;
      delete wanParameters.size;
      delete wanParameters.quality;
    }
    if (effectiveRatio !== undefined) wanParameters.ratio = effectiveRatio;
    if (axes.generateAudio !== undefined) wanParameters.audio = axes.generateAudio;
    const promptExtend = req.prompt_extend !== undefined ? req.prompt_extend : req.enable_prompt_expansion;
    if (promptExtend !== undefined) wanParameters.prompt_extend = promptExtend;
    for (const key of ["watermark", "seed", "shot_type"]) {
      if (req[key] !== undefined) wanParameters[key] = req[key];
    }
    if (Object.keys(wanParameters).length > 0) extra.parameters = wanParameters;
  } else {
    if (axes.duration !== undefined) extra.duration = axes.duration;
    if (effectiveRatio !== undefined) extra.ratio = effectiveRatio;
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

  const hasMedia = body.content.some(function (item) {
    return item.type !== "text";
  });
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
  return {
    taskId: taskId,
    taskData: body,
    state: { media: "video" },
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

  if (status === "cancelled" || status === "canceled" || status === "failed" || status === "failure" || status === "error" || status === "expired" || failure) {
    return { status: "FAILURE", reason: failure || "Qihoo 360 video task failed" };
  }
  if (status === "success" || status === "succeeded" || status === "completed") {
    if (!url) {
      return { status: "UNKNOWN", reason: "upstream reported success without output url" };
    }
    return { status: "SUCCESS", progress: "100%", url: url };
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

  const axes = normalizeVideoBillingAxes(req);
  validateVideoModelAxes(axes, ctx.model, ctx.upstreamModel);
  const wan3 = isWan3Model(ctx.model, ctx.upstreamModel);
  const minimaxContract = resolveMinimaxContract(ctx.model, ctx.upstreamModel);
  const defaultDuration = minimaxContract ? minimaxContract.defaultDuration : 5;
  const defaultResolution = minimaxContract ? minimaxContract.defaultResolution : "1080P";
  let seconds = axes.duration !== undefined ? axes.duration : defaultDuration;
  if (wan3 && hasWan3ReferenceVideo(req)) {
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
  const hasImageData = Array.isArray(payload.data) || Boolean(dataObj && (trimmed(dataObj.url) || trimmed(dataObj.b64_json)));
  if (isImageModel(task && task.model, modelName) || hasImageData) {
    const delivered = countDeliveredImages(payload);
    if (delivered === 0) return {};
    return { image_count: Math.min(delivered, MAX_IMAGES) };
  }

  const data = plainObject(payload.data) || payload;
  const extraData = parseExtraData(data.extra_data !== undefined ? data.extra_data : payload.extra_data) || {};
  const usage = plainObject(payload.usage) || plainObject(data.usage) || {};
  const facts = {};
  const wan3 = isWan3Model(task && task.model, modelName);

  if (wan3) {
    const rawInput =
      extraData.input_video_duration !== undefined
        ? extraData.input_video_duration
        : data.input_video_duration !== undefined
          ? data.input_video_duration
          : usage.input_video_duration;
    const rawOutput =
      extraData.output_video_duration !== undefined
        ? extraData.output_video_duration
        : data.output_video_duration !== undefined
          ? data.output_video_duration
          : usage.output_video_duration !== undefined
            ? usage.output_video_duration
            : data.duration !== undefined
              ? data.duration
              : extraData.duration !== undefined
                ? extraData.duration
                : usage.duration;
    // Match alibaba/plugin.js wan3.0-video: both input and output video durations are
    // required to establish total billable seconds; partial statistics keep the reservation.
    if (rawInput !== undefined && rawInput !== null && rawOutput !== undefined && rawOutput !== null) {
      const inputSec = parseNonNegativeNumber(rawInput);
      const outputSec = parseNonNegativeNumber(rawOutput);
      if (inputSec !== null && outputSec !== null) {
        const total = inputSec + outputSec;
        if (total > 0 && total <= MAX_SETTLE_VIDEO_SECONDS) {
          facts.seconds = total;
        }
      }
    }
  } else {
    const duration =
      parsePositiveNumber(data.duration) ||
      parsePositiveNumber(extraData.output_video_duration) ||
      parsePositiveNumber(extraData.duration);
    if (duration !== null && duration <= MAX_VIDEO_SECONDS) {
      facts.seconds = duration;
    }
  }
  const rawRes = trimmed(data.resolution || payload.resolution || extraData.resolution).toUpperCase();
  if (VIDEO_RESOLUTIONS.includes(rawRes)) {
    facts.resolution = rawRes;
  } else {
    const sr = parsePositiveNumber(extraData.SR !== undefined ? extraData.SR : extraData.sr);
    if (sr !== null && Number.isInteger(sr)) {
      const srLabel = String(sr) + "P";
      if (VIDEO_RESOLUTIONS.includes(srLabel)) facts.resolution = srLabel;
    }
  }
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
  const url = extractVideoUrl(ctx.data !== undefined ? ctx.data : ctx.task && ctx.task.data);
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
          if (fields[name].length > 1) throw new Error(name + " must be provided once");
          req[name] = fields[name][0];
        }
        if (req.n !== undefined) {
          if (typeof req.n === "string" && req.n.trim() === "") delete req.n;
          else req.n = Number(req.n);
        }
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

      if (req.stream !== undefined && req.stream !== false && req.stream !== "false") {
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

      const requestBody = Object.assign({}, req, {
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
          if (fields[name].length > 1) throw new Error(name + " must be provided once");
          req[name] = fields[name][0];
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

      const hasPrompt = Boolean(trimmed(req.prompt)) || (Array.isArray(req.content) && req.content.length > 0);
      if (!hasPrompt) throw new Error("prompt is required");
      const requestBody = Object.assign({}, req, { model: model });
      const axes = normalizeVideoBillingAxes(requestBody);
      validateVideoModelAxes(axes, model, ctx.upstreamModel);
      return {
        kind: "submit",
        model: model,
        action: "text_to_video",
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
