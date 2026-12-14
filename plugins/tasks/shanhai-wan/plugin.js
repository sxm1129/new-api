const VIDEO_MODELS = ["wan3.0-video"];
const ALLOWED_RESOLUTIONS = ["480P", "720P", "1080P"];
const MAX_VIDEO_SECONDS = 30;
const MAX_SETTLE_VIDEO_SECONDS = 3600;
const DEFAULT_VIDEO_SECONDS = 5;
const DEFAULT_VIDEO_RESOLUTION = "1080P";
const MAX_INPUT_IMAGE_BYTES = 20 * 1024 * 1024;

export const meta = {
  apiVersion: 1,
  key: "shanhai-wan",
  name: "Shanhai Wan",
  description: {
    en: "Shanhai Nova OpenAPI Wan 3.0 video generation",
    zh: "山海 Nova OpenAPI Wan 3.0 视频生成",
  },
  version: "1.0.0",
  author: { name: "QuantumNous" },
  baseUrl: "https://nova.shanhaix.com",
  models: VIDEO_MODELS,
  fetchMode: "per_task",
  protocols: ["openai_video"],
  usageSchema: {
    seconds: {
      type: "number",
      unit: "second",
      description: { en: "Video generation unit price", zh: "视频生成单价" },
    },
    resolution: {
      enum: ALLOWED_RESOLUTIONS,
      enumLabels: {
        "480P": { en: "480P", zh: "480P" },
        "720P": { en: "720P", zh: "720P" },
        "1080P": { en: "1080P", zh: "1080P" },
      },
      description: { en: "Output video resolution", zh: "输出视频分辨率" },
    },
  },
};

function trimmed(value) {
  return typeof value === "string" ? value.trim() : "";
}

function plainObject(value) {
  return value && typeof value === "object" && !Array.isArray(value) ? value : null;
}

function isFileRefObject(value) {
  return Boolean(plainObject(value) && typeof value.__fileRef === "string" && value.__fileRef.trim());
}

function resolveOpenApiBase(baseUrl) {
  const base = trimmed(baseUrl || meta.baseUrl).replace(/\/+$/, "");
  if (base.endsWith("/open/v1")) return base;
  const stripped = base.replace(/\/api\/v3(?:\/contents\/generations\/tasks)?$/i, "").replace(/\/+$/, "");
  return stripped + "/open/v1";
}

function assertAllowedShanhaiMediaRef(raw) {
  const s = raw.trim();
  if (!s) return "";
  if (/^[a-z][a-z0-9+.-]*:/i.test(s) && !/^(?:https?:\/\/|data:|asset:\/\/)/i.test(s)) {
    throw new Error("Unsupported media URL scheme");
  }
  return s;
}

function toMediaRef(value) {
  if (isFileRefObject(value)) return value;
  if (typeof value === "string") return assertAllowedShanhaiMediaRef(value);
  const obj = plainObject(value);
  if (!obj) return "";
  if (typeof obj.url === "string" && obj.url.trim()) return assertAllowedShanhaiMediaRef(obj.url);
  if (isFileRefObject(obj.url)) return obj.url;
  const nested = plainObject(obj.image_url) || plainObject(obj.video_url) || plainObject(obj.audio_url);
  if (nested) {
    if (typeof nested.url === "string" && nested.url.trim()) return assertAllowedShanhaiMediaRef(nested.url);
    if (isFileRefObject(nested.url)) return nested.url;
  }
  return "";
}

function pushUniqueRef(arr, ref) {
  if (!ref) return;
  for (const item of arr) {
    if (typeof item === "string" && typeof ref === "string" && item === ref) return;
    if (isFileRefObject(item) && isFileRefObject(ref) && item.__fileRef === ref.__fileRef) return;
  }
  arr.push(ref);
}

function pickFirstDefined(list) {
  for (const val of list) {
    if (val !== undefined && val !== null && val !== "") return val;
  }
  return undefined;
}

const ALLOWED_EXTRA_BODY_BENIGN_KEYS = new Set([
  "seed",
  "negative_prompt",
  "watermark",
  "prompt_extend",
  "shot_type",
]);

const ALLOWED_EXTRA_BODY_OVERLAP_KEYS = new Set([
  "duration",
  "duration_seconds",
  "seconds",
  "resolution",
  "size",
  "ratio",
  "aspect_ratio",
  "generate_audio",
  "generateaudio",
  "audio",
]);

function parseDurationToken(raw) {
  if (typeof raw !== "number" && (typeof raw !== "string" || !raw.trim())) {
    throw new Error("duration must be -1 or an integer between 1 and " + MAX_VIDEO_SECONDS);
  }
  const num = Number(raw);
  if (!Number.isInteger(num)) {
    throw new Error("duration must be -1 or an integer between 1 and " + MAX_VIDEO_SECONDS);
  }
  if (num === -1) {
    // Vendor-chosen duration: reserve maximum allowed length and settle on completion.
    return { provided: true, value: -1, reserveSeconds: MAX_VIDEO_SECONDS };
  }
  if (num < 1 || num > MAX_VIDEO_SECONDS) {
    throw new Error("duration must be -1 or an integer between 1 and " + MAX_VIDEO_SECONDS);
  }
  return { provided: true, value: num, reserveSeconds: num };
}

function parseRequestedDuration(req) {
  const paramsObj = plainObject(req.parameters) || {};
  let duration;
  for (const raw of [req.duration, req.duration_seconds, req.seconds, paramsObj.duration, paramsObj.duration_seconds]) {
    if (raw == null || raw === "") continue;
    const parsed = parseDurationToken(raw);
    if (duration && parsed.value !== duration.value) throw new Error("Conflicting duration parameters");
    duration = parsed;
  }
  return duration || { provided: false, value: null, reserveSeconds: DEFAULT_VIDEO_SECONDS };
}

function validateAndParseExtraBody(req, allowStringBoolean, durationInfo, resInfo, topGenerateAudio) {
  const obj = plainObject(req);
  if (!obj) return new Map();
  const paramsObj = plainObject(obj.parameters) || {};
  const topRatio = pickFirstDefined([obj.ratio, obj.aspect_ratio, paramsObj.ratio, paramsObj.aspect_ratio]);
  const topRatioNorm = topRatio !== undefined ? trimmed(String(topRatio)) : "";

  // Compatible failover options have no verified Nova wire mapping. Keep
  // them out of the submission, but never silently accept conflicting values.
  const options = new Map();
  for (const fieldKey of ["extra_body", "extraBody"]) {
    const raw = obj[fieldKey];
    if (raw === undefined || raw === null) continue;
    let extraObj = null;
    if (typeof raw === "string") {
      const s = raw.trim();
      if (s === "") continue;
      if (allowStringBoolean) {
        try {
          extraObj = plainObject(JSON.parse(s));
        } catch (_err) {
          throw new Error(fieldKey + " must be a JSON object");
        }
      }
      if (!extraObj) {
        throw new Error(fieldKey + " must be an object");
      }
    } else {
      extraObj = plainObject(raw);
      if (!extraObj) {
        throw new Error(fieldKey + " must be an object");
      }
    }

    const seenKeys = new Set();
    let extraRatio = "";
    for (const key of Object.getOwnPropertyNames(extraObj)) {
      const lower = key.toLowerCase();
      if (lower === "__proto__" || lower === "constructor" || lower === "prototype") {
        throw new Error("Forbidden key in " + fieldKey + ": " + key);
      }
      if (seenKeys.has(lower)) {
        throw new Error("Duplicate key in " + fieldKey + ": " + key);
      }
      seenKeys.add(lower);

      const val = extraObj[key];
      if (val === undefined || val === null) continue;

      if (ALLOWED_EXTRA_BODY_BENIGN_KEYS.has(lower)) {
        let normalized = val;
        if (lower === "seed") {
          const seedNum = Number(val);
          if ((typeof val !== "number" && (typeof val !== "string" || !val.trim())) || !Number.isSafeInteger(seedNum)) {
            throw new Error("extra_body.seed must be an integer");
          }
          normalized = seedNum;
        } else if (lower === "negative_prompt" || lower === "shot_type") {
          if (typeof val !== "string") {
            throw new Error("extra_body." + lower + " must be a string");
          }
        } else if (lower === "watermark" || lower === "prompt_extend") {
          normalized = parseStrictOptionalBoolean(val, "extra_body." + lower, allowStringBoolean);
          if (allowStringBoolean) extraObj[key] = normalized;
        }
        for (let other of [obj[lower], paramsObj[lower], options.get(lower)]) {
          if (other == null) continue;
          if (lower === "seed") {
            if (typeof other !== "number" && (typeof other !== "string" || !other.trim())) {
              throw new Error("seed must be an integer");
            }
            other = Number(other);
          }
          if (lower === "watermark" || lower === "prompt_extend") other = parseStrictOptionalBoolean(other, lower, allowStringBoolean);
          if (other !== normalized) throw new Error("Conflicting " + lower + " parameters");
        }
        options.set(lower, normalized);
        continue;
      }

      if (!ALLOWED_EXTRA_BODY_OVERLAP_KEYS.has(lower)) {
        throw new Error("Unsupported extra_body field '" + key + "' for Shanhai Wan");
      }

      if (lower === "duration" || lower === "duration_seconds" || lower === "seconds") {
        const parsedDur = parseDurationToken(val);
        const expectedValue = durationInfo.provided ? durationInfo.value : DEFAULT_VIDEO_SECONDS;
        if (parsedDur.value !== expectedValue) {
          throw new Error("Conflicting " + fieldKey + "." + key + " parameter");
        }
      } else if (lower === "resolution" || lower === "size") {
        const parsedRes = parseResolutionToken(val);
        if (!parsedRes || parsedRes.resolution !== resInfo.value) {
          throw new Error("Conflicting " + fieldKey + "." + key + " parameter");
        }
      } else if (lower === "ratio" || lower === "aspect_ratio") {
        if (typeof val !== "string") {
          throw new Error("extra_body." + lower + " must be a string");
        }
        const ratioVal = val.trim();
        if (!ratioVal) continue;
        if (topRatioNorm && ratioVal !== topRatioNorm) {
          throw new Error("Conflicting " + fieldKey + "." + key + " parameter");
        }
        if (extraRatio && ratioVal !== extraRatio) {
          throw new Error("Conflicting " + fieldKey + " ratio parameters");
        }
        extraRatio = ratioVal;
      } else if (lower === "generate_audio" || lower === "generateaudio") {
        const parsedBool = parseStrictOptionalBoolean(val, fieldKey + "." + key, allowStringBoolean);
        if (allowStringBoolean) extraObj[key] = parsedBool;
        if (parsedBool !== undefined && topGenerateAudio !== undefined && parsedBool !== topGenerateAudio) {
          throw new Error("Conflicting generate_audio parameters");
        }
      } else if (lower === "audio") {
        if (typeof val === "boolean") {
          if (topGenerateAudio !== undefined && val !== topGenerateAudio) {
            throw new Error("Conflicting generate_audio parameters");
          }
        } else if (typeof val === "string") {
          const s = val.trim();
          if (!s) continue;
          const lowerAudio = s.toLowerCase();
          if (allowStringBoolean && (lowerAudio === "true" || lowerAudio === "false")) {
            const b = lowerAudio === "true";
            if (topGenerateAudio !== undefined && b !== topGenerateAudio) {
              throw new Error("Conflicting generate_audio parameters");
            }
          } else {
            assertAllowedShanhaiMediaRef(s);
          }
        } else {
          throw new Error(fieldKey + ".audio must be a boolean or URL string");
        }
      }
    }
  }
  return options;
}

function parseStrictOptionalBoolean(val, fieldName, allowStringBoolean) {
  if (val === undefined || val === null) return undefined;
  if (typeof val === "boolean") return val;
  if (allowStringBoolean && typeof val === "string") {
    const lower = val.trim().toLowerCase();
    if (lower === "") return undefined;
    if (lower === "true") return true;
    if (lower === "false") return false;
  }
  throw new Error(fieldName + " must be a boolean");
}

function resolveGenerateAudio(req, allowStringBoolean) {
  const paramsObj = plainObject(req.parameters) || {};
  const candidates = [
    ["generateAudio", req.generateAudio],
    ["generate_audio", req.generate_audio],
    ["parameters.generateAudio", paramsObj.generateAudio],
    ["parameters.generate_audio", paramsObj.generate_audio],
  ];
  const parsedValues = [];
  for (const pair of candidates) {
    const parsed = parseStrictOptionalBoolean(pair[1], pair[0], allowStringBoolean);
    if (parsed !== undefined) parsedValues.push(parsed);
  }
  for (const audioPair of [
    ["audio", req.audio],
    ["parameters.audio", paramsObj.audio],
  ]) {
    const rawAudio = audioPair[1];
    if (rawAudio === undefined || rawAudio === null) continue;
    if (typeof rawAudio === "boolean") {
      parsedValues.push(rawAudio);
    } else if (allowStringBoolean && typeof rawAudio === "string") {
      const lower = rawAudio.trim().toLowerCase();
      if (lower === "true") parsedValues.push(true);
      else if (lower === "false") parsedValues.push(false);
    } else if (typeof rawAudio !== "string") {
      throw new Error(audioPair[0] + " must be a boolean or URL string");
    }
  }
  if (parsedValues.length === 0) return undefined;
  for (let i = 1; i < parsedValues.length; i++) {
    if (parsedValues[i] !== parsedValues[0]) {
      throw new Error("Conflicting generate_audio parameters");
    }
  }
  return parsedValues[0];
}

function hasReferenceVideos(req) {
  return extractMediaInputs(req).refVideos.length > 0;
}

function parseResolutionToken(raw) {
  const text = trimmed(String(raw));
  if (!text) return null;
  const upper = text.toUpperCase();
  if (ALLOWED_RESOLUTIONS.includes(upper)) {
    return { resolution: upper, ratio: undefined };
  }
  const dims = /^(\d{2,5})\s*[xX*×]\s*(\d{2,5})$/.exec(text);
  if (dims) {
    const w = Number(dims[1]);
    const h = Number(dims[2]);
    if (!Number.isInteger(w) || !Number.isInteger(h) || w <= 0 || h <= 0) {
      throw new Error("Unsupported size '" + text + "'");
    }
    const shortSide = Math.min(w, h);
    const longSide = Math.max(w, h);
    if (shortSide > 1440 || longSide > 2048) {
      throw new Error("Unsupported resolution size '" + text + "'; expected 480P, 720P, or 1080P");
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
  throw new Error("Unsupported resolution '" + upper + "'; expected 480P, 720P, or 1080P");
}

function parseRequestedResolution(req) {
  const paramsObj = plainObject(req.parameters) || {};
  let chosen;
  let inferredRatio;
  for (const raw of [req.size, paramsObj.size, req.resolution, paramsObj.resolution]) {
    if (raw == null || raw === "") continue;
    const parsed = parseResolutionToken(raw);
    if (!parsed) continue;
    if (chosen && chosen.resolution !== parsed.resolution) throw new Error("Conflicting resolution and size parameters");
    chosen = parsed;
    if (!inferredRatio) inferredRatio = parsed.ratio;
  }
  // Reserve the estimate without forcing a resolution on an unspecified request.
  if (!chosen) return { provided: false, value: DEFAULT_VIDEO_RESOLUTION, inferredRatio: undefined };
  return {
    provided: true,
    value: chosen.resolution,
    inferredRatio: inferredRatio,
  };
}

function extractMediaInputs(req) {
  const inputObj = plainObject(req.input) || {};
  const firstFrameCandidate = pickFirstDefined([
    req.firstFrame,
    req.first_frame,
    req.first_frame_url,
    req.first_frame_image,
    req.image_url,
    req.image,
    req.input_reference,
    inputObj.img_url,
    inputObj.image_url,
  ]);
  const lastFrameCandidate = pickFirstDefined([req.lastFrame, req.last_frame, req.last_frame_url, req.last_frame_image, req.end_frame]);

  let firstFrame = toMediaRef(firstFrameCandidate);
  let lastFrame = toMediaRef(lastFrameCandidate);
  const refImages = [];
  const refVideos = [];
  const refAudios = [];

  const rawRefImages = req.refImages || req.ref_images || req.reference_images || req.images;
  if (Array.isArray(rawRefImages)) {
    for (const item of rawRefImages) pushUniqueRef(refImages, toMediaRef(item));
  }

  const rawRefVideos = [req.video, req.video_url, req.input_video, inputObj.video, inputObj.video_url, inputObj.input_video]
    .concat(Array.isArray(req.refVideos) ? req.refVideos : [])
    .concat(Array.isArray(req.reference_videos) ? req.reference_videos : [])
    .concat(Array.isArray(req.ref_videos) ? req.ref_videos : [])
    .concat(Array.isArray(inputObj.refVideos) ? inputObj.refVideos : [])
    .concat(Array.isArray(inputObj.reference_videos) ? inputObj.reference_videos : [])
    .concat(Array.isArray(inputObj.ref_videos) ? inputObj.ref_videos : []);
  for (const item of rawRefVideos) pushUniqueRef(refVideos, toMediaRef(item));

  const rawRefAudios = [req.audio_url, typeof req.audio === "string" ? req.audio : "", req.reference_audio]
    .concat(Array.isArray(req.refAudios) ? req.refAudios : [])
    .concat(Array.isArray(req.reference_audios) ? req.reference_audios : []);
  for (const item of rawRefAudios) pushUniqueRef(refAudios, toMediaRef(item));

  if (Array.isArray(req.content)) {
    for (const item of req.content) {
      const part = plainObject(item);
      if (!part) continue;
      if (part.type === "image_url") {
        const u = toMediaRef(part.image_url !== undefined ? part.image_url : part.url);
        if (!u) continue;
        if (part.role === "last_frame" || part.role === "end_frame") {
          if (!lastFrame) lastFrame = u;
        } else if (part.role === "reference_image") {
          pushUniqueRef(refImages, u);
        } else if (!firstFrame) {
          firstFrame = u;
        } else {
          pushUniqueRef(refImages, u);
        }
      } else if (part.type === "video_url" || part.role === "reference_video") {
        pushUniqueRef(refVideos, toMediaRef(part.video_url !== undefined ? part.video_url : part.url));
      } else if (part.type === "audio_url") {
        pushUniqueRef(refAudios, toMediaRef(part.audio_url !== undefined ? part.audio_url : part.url));
      }
    }
  }

  for (const rawInputMedia of [inputObj.media, req.media]) {
    if (!Array.isArray(rawInputMedia)) continue;
    for (const item of rawInputMedia) {
      const part = plainObject(item);
      if (!part) continue;
      const u = toMediaRef(part.url !== undefined ? part.url : part.video_url);
      if (!u) continue;
      const t = trimmed(part.type).toLowerCase();
      if (t === "first_frame" && !firstFrame) firstFrame = u;
      else if ((t === "last_frame" || t === "end_frame") && !lastFrame) lastFrame = u;
      else if (t === "reference_video" || t === "video") pushUniqueRef(refVideos, u);
      else if (t === "reference_audio" || t === "audio") pushUniqueRef(refAudios, u);
      else pushUniqueRef(refImages, u);
    }
  }

  const hasMedia = Boolean(firstFrame || lastFrame || refImages.length || refVideos.length || refAudios.length);
  return {
    firstFrame: firstFrame,
    lastFrame: lastFrame,
    refImages: refImages,
    refVideos: refVideos,
    refAudios: refAudios,
    hasMedia: hasMedia,
  };
}

function extractPrompt(req) {
  const direct = trimmed(req.prompt);
  if (direct) return direct;
  const inputObj = plainObject(req.input);
  if (inputObj && trimmed(inputObj.prompt)) return trimmed(inputObj.prompt);
  if (trimmed(req.text)) return trimmed(req.text);
  if (Array.isArray(req.content)) {
    const parts = [];
    for (const item of req.content) {
      const part = plainObject(item);
      if (part && part.type === "text" && trimmed(part.text)) parts.push(trimmed(part.text));
    }
    if (parts.length > 0) return parts.join("\n");
  }
  return "";
}

export function buildSubmitRequest(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  if (req.prompt !== undefined && req.prompt !== null && typeof req.prompt !== "string") {
    throw new Error("prompt must be a string");
  }
  const paramsObj = plainObject(req.parameters) || {};
  const prompt = extractPrompt(req);

  const durationInfo = parseRequestedDuration(req);
  const resInfo = parseRequestedResolution(req);
  const generateAudio = resolveGenerateAudio(req, false);
  const compatibilityOptions = validateAndParseExtraBody(req, false, durationInfo, resInfo, generateAudio);
  if (compatibilityOptions.size) {
    console.log("Nova compatibility options omitted:", Array.from(compatibilityOptions.keys()).join(","));
  }
  const media = extractMediaInputs(req);

  if (!prompt && !media.hasMedia) {
    throw new Error("prompt is required");
  }

  const body = {
    model: trimmed(ctx.upstreamModel || ctx.model),
  };
  if (prompt) body.prompt = prompt;

  const ratio = pickFirstDefined([req.ratio, req.aspect_ratio, paramsObj.ratio, paramsObj.aspect_ratio, resInfo.inferredRatio]);
  if (ratio !== undefined) body.ratio = trimmed(String(ratio));
  if (resInfo.provided) body.resolution = resInfo.value;
  if (durationInfo.provided) body.duration = String(durationInfo.value);

  if (media.firstFrame) body.firstFrame = media.firstFrame;
  if (media.lastFrame) body.lastFrame = media.lastFrame;
  if (media.refImages.length > 0) body.refImages = media.refImages;
  if (media.refVideos.length > 0) body.refVideos = media.refVideos;
  if (media.refAudios.length > 0) body.refAudios = media.refAudios;

  if (generateAudio !== undefined) {
    body.generateAudio = generateAudio;
  }

  const headers = {
    "Content-Type": "application/json",
    "Idempotency-Key": utils.uuid(),
  };
  if (trimmed(ctx.apiKey)) headers.Authorization = "Bearer " + trimmed(ctx.apiKey);

  return {
    url: resolveOpenApiBase(ctx.baseUrl) + "/videos/generations",
    method: "POST",
    headers: headers,
    body: body,
    action: media.hasMedia ? "image_to_video" : "text_to_video",
  };
}

export function parseSubmitResponse(ctx, resp) {
  const body = plainObject(resp && resp.body) || {};
  const data = plainObject(body.data) || {};
  const taskId = trimmed(body.id || body.task_id || data.id || data.task_id);
  if (!taskId) {
    const errObj = plainObject(body.error);
    const msg = trimmed((errObj && errObj.message) || body.message || data.message) || "Shanhai Wan response missing task id";
    throw new Error(msg);
  }
  const req = plainObject(ctx && ctx.requestBody) || {};
  const result = {
    taskId: taskId,
    taskData: body,
  };
  if (hasReferenceVideos(req)) {
    result.state = { hasReferenceVideo: true };
  }
  return result;
}

export function buildQueryRequest(ctx) {
  const headers = {};
  if (trimmed(ctx.apiKey)) headers.Authorization = "Bearer " + trimmed(ctx.apiKey);
  return {
    url: resolveOpenApiBase(ctx.baseUrl) + "/videos/generations/" + encodeURIComponent(trimmed(ctx.taskId)),
    method: "GET",
    headers: headers,
  };
}

function extractVideoUrl(payload) {
  const obj = plainObject(payload) || {};
  const data = plainObject(obj.data) || {};
  const content = plainObject(obj.content) || plainObject(data.content) || {};
  const output = plainObject(obj.output) || plainObject(data.output) || {};
  const candidates = [
    content.video_url,
    content.videoUrl,
    data.video_url,
    data.videoUrl,
    data.url,
    output.video_url,
    output.videoUrl,
    obj.video_url,
    obj.videoUrl,
    obj.result_url,
    obj.url,
  ];
  for (const cand of candidates) {
    const s = trimmed(cand);
    if (/^https?:\/\/\S+$/i.test(s)) return s;
  }
  return "";
}

export function parseTaskResult(_ctx, body) {
  const obj = plainObject(body) || {};
  const data = plainObject(obj.data) || {};
  const status = trimmed(obj.status || data.status).toLowerCase();
  const errObj = plainObject(obj.error) || plainObject(data.error);
  const failReason = trimmed((errObj && errObj.message) || obj.failure_reason || data.failure_reason || obj.fail_reason || data.fail_reason);
  const videoUrl = extractVideoUrl(obj);

  if (status === "failed" || status === "failure" || status === "error" || status === "cancelled" || status === "canceled" || status === "expired") {
    return { status: "FAILURE", reason: failReason || "Shanhai Wan video generation failed" };
  }
  if (status === "succeeded" || status === "completed" || status === "success") {
    if (!videoUrl) return { status: "UNKNOWN", reason: "upstream reported success without output url" };
    return { status: "SUCCESS", progress: "100%", url: videoUrl };
  }
  if (status === "queued" || status === "pending" || status === "submitted") {
    return { status: "QUEUED" };
  }
  if (status === "processing" || status === "running" || status === "in_progress") {
    const res = { status: "IN_PROGRESS" };
    const prog = Number(obj.progress !== undefined ? obj.progress : data.progress);
    if (Number.isFinite(prog) && prog > 0 && prog < 100) res.progress = Math.floor(prog) + "%";
    return res;
  }
  return { status: "UNKNOWN", reason: "unrecognized status: " + status };
}

export function extractUsage(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  const durationInfo = parseRequestedDuration(req);
  const resInfo = parseRequestedResolution(req);
  const generateAudio = resolveGenerateAudio(req, false);
  validateAndParseExtraBody(req, false, durationInfo, resInfo, generateAudio);
  // Reference videos can expand billable duration; reserve max length and settle on completion.
  const seconds = hasReferenceVideos(req) ? MAX_VIDEO_SECONDS : durationInfo.reserveSeconds;
  return {
    seconds: seconds,
    resolution: resInfo.value,
  };
}

function parsePositiveNumber(value) {
  if (typeof value === "number") return Number.isFinite(value) && value > 0 ? value : null;
  if (typeof value === "string" && value.trim()) {
    const n = Number(value.trim());
    return Number.isFinite(n) && n > 0 ? n : null;
  }
  return null;
}

function parseNonNegativeNumber(value) {
  if (typeof value === "number") return Number.isFinite(value) && value >= 0 ? value : null;
  if (typeof value === "string" && value.trim()) {
    const n = Number(value.trim());
    return Number.isFinite(n) && n >= 0 ? n : null;
  }
  return null;
}

export function extractUsageOnComplete(task, _taskResult, body) {
  const obj = plainObject(body) || {};
  const data = plainObject(obj.data) || {};
  const usage = plainObject(obj.usage) || plainObject(data.usage) || {};
  const metaObj = plainObject(obj.metadata) || plainObject(data.metadata) || {};
  const taskState = plainObject(task && task.state) || {};
  const taskReqBody = plainObject(task && task.requestBody);
  const hasRefVideo =
    taskState.hasReferenceVideo === true ||
    Boolean(taskReqBody && hasReferenceVideos(taskReqBody));
  const facts = {};

  const rawInput = pickFirstDefined([
    usage.input_video_duration,
    obj.input_video_duration,
    data.input_video_duration,
    metaObj.input_video_duration,
  ]);
  const rawOutput = pickFirstDefined([
    usage.output_video_duration,
    obj.output_video_duration,
    data.output_video_duration,
    metaObj.output_video_duration,
    usage.duration,
    usage.duration_seconds,
    obj.duration,
    obj.duration_seconds,
    data.duration,
    data.duration_seconds,
    metaObj.duration,
    metaObj.duration_seconds,
  ]);

  if (hasRefVideo) {
    // Reference-video tasks reserve MAX_VIDEO_SECONDS (30s) upfront because upstream bills
    // input + output video duration. When upstream omits input_video_duration (or output
    // duration is missing/invalid), retain the full reservation rather than underbilling.
    if (rawInput === undefined) {
      return {};
    }
    const inputSec = parseNonNegativeNumber(rawInput);
    const outputSec = parseNonNegativeNumber(rawOutput);
    if (inputSec === null || outputSec === null) {
      return {};
    }
    const total = inputSec + outputSec;
    if (total <= 0 || total > MAX_SETTLE_VIDEO_SECONDS) {
      return {};
    }
    facts.seconds = total;
  } else if (rawInput !== undefined) {
    const inputSec = parseNonNegativeNumber(rawInput);
    const outputSec = parseNonNegativeNumber(rawOutput);
    if (inputSec !== null && outputSec !== null) {
      const total = inputSec + outputSec;
      if (total > 0 && total <= MAX_SETTLE_VIDEO_SECONDS) {
        facts.seconds = total;
      }
    }
  } else {
    const durCandidates = [
      usage.output_video_duration,
      usage.duration,
      usage.duration_seconds,
      obj.output_video_duration,
      obj.duration,
      obj.duration_seconds,
      data.output_video_duration,
      data.duration,
      data.duration_seconds,
      metaObj.output_video_duration,
      metaObj.duration,
      metaObj.duration_seconds,
    ];
    for (const cand of durCandidates) {
      const n = parsePositiveNumber(cand);
      if (n !== null && n <= MAX_SETTLE_VIDEO_SECONDS) {
        facts.seconds = n;
        break;
      }
    }
  }

  let measured;
  for (const source of [obj, data, plainObject(obj.usage), plainObject(data.usage), plainObject(obj.metadata), plainObject(data.metadata)]) {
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
      if (!ALLOWED_RESOLUTIONS.includes(label) || (measured && measured !== label)) return facts;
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
  openai_video: {
    decodeRequest: function (ctx) {
      const model = trimmed(ctx.model);
      if (!model) throw new Error("model is required");
      let req = {};
      const isMultipart = Boolean(ctx.body && (ctx.body.kind === "multipart" || ctx.body.kind === "form"));
      if (ctx.body && ctx.body.kind === "json") {
        const src = plainObject(ctx.body.value);
        if (!src) throw new Error("request body must be an object");
        for (const key of Object.keys(src)) {
          const lower = key.toLowerCase();
          if (lower === "__proto__" || lower === "constructor" || lower === "prototype") continue;
          Object.defineProperty(req, key, {
            value: src[key],
            writable: true,
            enumerable: true,
            configurable: true,
          });
        }
      } else if (isMultipart) {
        const fields = ctx.body.fields || {};
        for (const name of Object.keys(fields)) {
          const lowerName = name.toLowerCase();
          if (lowerName === "__proto__" || lowerName === "constructor" || lowerName === "prototype") continue;
          if (fields[name].length > 1) throw new Error(name + " must be provided once");
          Object.defineProperty(req, name, {
            value: fields[name][0],
            writable: true,
            enumerable: true,
            configurable: true,
          });
        }
        for (const boolKey of ["generate_audio", "generateAudio", "watermark", "prompt_extend"]) {
          if (req[boolKey] === undefined) continue;
          const parsedBool = parseStrictOptionalBoolean(req[boolKey], boolKey, true);
          if (parsedBool === undefined) delete req[boolKey];
          else req[boolKey] = parsedBool;
        }
        if (typeof req.audio === "string") {
          const lowerAudio = req.audio.trim().toLowerCase();
          if (lowerAudio === "") delete req.audio;
          else if (lowerAudio === "true") req.audio = true;
          else if (lowerAudio === "false") req.audio = false;
        }
        for (const file of ctx.body.files || []) {
          if (file.field === "input_reference" || file.field === "image" || file.field === "first_frame") {
            const mimeType = trimmed(file.mimeType).toLowerCase();
            req.firstFrame = {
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

      if (req.prompt !== undefined && req.prompt !== null && typeof req.prompt !== "string") {
        throw new Error("prompt must be a string");
      }
      const resolvedAudio = resolveGenerateAudio(req, isMultipart);
      delete req.generate_audio;
      delete req.generateAudio;
      if (resolvedAudio !== undefined) {
        req.generate_audio = resolvedAudio;
      }

      const requestBody = Object.assign({}, req, { model: model });
      const durationInfo = parseRequestedDuration(requestBody);
      const resInfo = parseRequestedResolution(requestBody);
      if (isMultipart) {
        for (const extraKey of ["extra_body", "extraBody"]) {
          if (typeof requestBody[extraKey] === "string") {
            const trimmedExtra = requestBody[extraKey].trim();
            if (trimmedExtra === "") delete requestBody[extraKey];
            else requestBody[extraKey] = JSON.parse(trimmedExtra);
          }
        }
      }
      validateAndParseExtraBody(requestBody, isMultipart, durationInfo, resInfo, resolvedAudio);
      const media = extractMediaInputs(requestBody);
      const prompt = extractPrompt(requestBody);
      if (!prompt && !media.hasMedia) {
        throw new Error("prompt is required");
      }
      return {
        kind: "submit",
        model: model,
        action: media.hasMedia ? "image_to_video" : "text_to_video",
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
