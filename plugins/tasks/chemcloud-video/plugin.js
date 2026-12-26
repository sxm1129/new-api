const KLING_MODELS = ["kling-4.5-preview"];
const MAGI_MODELS = ["magi-2.0"];
const ALL_MODELS = KLING_MODELS.concat(MAGI_MODELS);

const MODEL_RESOLUTIONS = {
  "kling-4.5-preview": ["480P", "1080P"],
  "magi-2.0": ["1080P"],
};

const DEFAULT_VIDEO_SECONDS = 5;
const MAX_VIDEO_SECONDS = 30;
const MAX_SETTLE_VIDEO_SECONDS = 3600;
const DEFAULT_VIDEO_RESOLUTION = "1080P";
const MAX_INPUT_IMAGE_BYTES = 20 * 1024 * 1024;

const VIDEO_SECONDS_SCHEMA = {
  type: "number",
  unit: "second",
  description: { en: "Video generation unit price", zh: "视频生成单价" },
};

const KLING_RESOLUTION_SCHEMA = {
  enum: ["480P", "1080P"],
  enumLabels: {
    "480P": { en: "480P", zh: "480P" },
    "1080P": { en: "1080P", zh: "1080P" },
  },
  description: { en: "Output video resolution", zh: "输出视频分辨率" },
};

const MAGI_RESOLUTION_SCHEMA = {
  enum: ["1080P"],
  enumLabels: {
    "1080P": { en: "1080P", zh: "1080P" },
  },
  description: { en: "Output video resolution", zh: "输出视频分辨率" },
};

export const meta = {
  apiVersion: 1,
  key: "chemcloud-video",
  name: "ChemCloud Video",
  description: {
    en: "ChemCloud OpenAI-compatible video generation (Kling 4.5, Magi 2.0)",
    zh: "芯化和云 OpenAI 兼容视频生成（可灵 4.5、Magi 2.0）",
  },
  version: "1.0.0",
  author: { name: "QuantumNous" },
  baseUrl: "https://apihub.chem-cloud.cn",
  models: ALL_MODELS,
  fetchMode: "per_task",
  protocols: [{ name: "openai_responses", supports: ["stream", "sync", "background"] }, "openai_video"],
  usageSchema: {
    seconds: VIDEO_SECONDS_SCHEMA,
    resolution: KLING_RESOLUTION_SCHEMA,
  },
  usageExamples: [
    { label: "480P · 5s", facts: { seconds: 5, resolution: "480P" } },
    { label: "1080P · 5s", facts: { seconds: 5, resolution: "1080P" } },
  ],
  usageProfiles: [
    {
      models: KLING_MODELS,
      schema: {
        seconds: VIDEO_SECONDS_SCHEMA,
        resolution: KLING_RESOLUTION_SCHEMA,
      },
      examples: [
        { label: "480P · 5s", facts: { seconds: 5, resolution: "480P" } },
        { label: "1080P · 5s", facts: { seconds: 5, resolution: "1080P" } },
      ],
    },
    {
      models: MAGI_MODELS,
      schema: {
        seconds: VIDEO_SECONDS_SCHEMA,
        resolution: MAGI_RESOLUTION_SCHEMA,
      },
      examples: [{ label: "1080P · 5s", facts: { seconds: 5, resolution: "1080P" } }],
    },
  ],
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

function allowedResolutionsForModel(modelName) {
  const key = trimmed(modelName).toLowerCase();
  if (Object.prototype.hasOwnProperty.call(MODEL_RESOLUTIONS, key)) {
    return MODEL_RESOLUTIONS[key];
  }
  return ["480P", "1080P"];
}

function normalizeResolutionToken(raw) {
  if (raw === undefined || raw === null) return null;
  const s = String(raw).trim();
  if (!s) return null;
  const upper = s.toUpperCase();
  if (upper === "480P" || upper === "480") return "480P";
  if (upper === "1080P" || upper === "1080") return "1080P";
  const dim = /^(\d{3,4})\s*[xX*]\s*(\d{3,4})$/.exec(s);
  if (dim) {
    const shortSide = Math.min(Number(dim[1]), Number(dim[2]));
    if (shortSide <= 540) return "480P";
    if (shortSide >= 900) return "1080P";
  }
  return "";
}

function parseRequestedDuration(req) {
  let resolved = null;
  for (const raw of [req.duration, req.duration_seconds, req.seconds]) {
    if (raw === undefined || raw === null || raw === "") continue;
    if (typeof raw !== "number" && (typeof raw !== "string" || !raw.trim())) {
      throw new Error("duration must be an integer between 1 and " + MAX_VIDEO_SECONDS);
    }
    const n = Number(raw);
    if (!Number.isInteger(n) || n < 1 || n > MAX_VIDEO_SECONDS) {
      throw new Error("duration must be an integer between 1 and " + MAX_VIDEO_SECONDS);
    }
    if (resolved !== null && resolved !== n) {
      throw new Error("Conflicting duration parameters");
    }
    resolved = n;
  }
  return resolved !== null ? resolved : DEFAULT_VIDEO_SECONDS;
}

function parseRequestedResolution(req, modelName) {
  const allowed = allowedResolutionsForModel(modelName);
  let resolved = null;
  for (const raw of [req.resolution, req.size]) {
    if (raw === undefined || raw === null || raw === "") continue;
    const norm = normalizeResolutionToken(raw);
    if (!norm || !allowed.includes(norm)) {
      throw new Error("Unsupported resolution '" + String(raw) + "' for " + modelName + "; allowed: " + allowed.join(", "));
    }
    if (resolved !== null && resolved !== norm) {
      throw new Error("Conflicting resolution parameters");
    }
    resolved = norm;
  }
  return resolved || (allowed.includes(DEFAULT_VIDEO_RESOLUTION) ? DEFAULT_VIDEO_RESOLUTION : allowed[allowed.length - 1]);
}

function normalizeImageRef(value) {
  if (isFileRefObject(value)) return value;
  const s = trimmed(value);
  if (!s) return "";
  if (/^(?:https?:\/\/|data:image\/)/i.test(s)) return s;
  throw new Error("Unsupported image reference URL scheme");
}

function resolveImageRef(req) {
  for (const cand of [req.image, req.image_url, req.first_frame, req.input_reference]) {
    if (cand === undefined || cand === null || cand === "") continue;
    return normalizeImageRef(cand);
  }
  return "";
}

function resolveVideosApiBase(baseUrl) {
  const base = trimmed(baseUrl || meta.baseUrl).replace(/\/+$/, "");
  if (base.endsWith("/v1")) return base;
  return base + "/v1";
}

function isChemCloudContentProxyUrl(rawUrl) {
  const s = trimmed(rawUrl);
  if (!s) return false;
  return /\/videos\/[^/?#]+\/content(?:[/?#]|$)/i.test(s);
}

function extractDirectVideoUrl(data) {
  const obj = plainObject(data);
  if (!obj) return "";
  const nestedData = plainObject(obj.data) || {};
  const nestedOutput = plainObject(obj.output) || {};
  for (const cand of [obj.url, obj.video_url, nestedData.url, nestedData.video_url, nestedOutput.url, nestedOutput.video_url]) {
    const s = trimmed(cand);
    if (s && /^https?:\/\//i.test(s) && !isChemCloudContentProxyUrl(s)) {
      return s;
    }
  }
  return "";
}

function responsesInput(req) {
  const texts = [];
  const images = [];
  const input = req.input;
  if (typeof input === "string") {
    texts.push(input);
  } else if (Array.isArray(input)) {
    for (const item of input) {
      if (typeof item === "string") {
        texts.push(item);
        continue;
      }
      if (!item || typeof item !== "object" || Array.isArray(item)) continue;
      const content = item.content === undefined ? [item] : Array.isArray(item.content) ? item.content : [item.content];
      for (const part of content) {
        if (typeof part === "string") {
          texts.push(part);
          continue;
        }
        if (!part || typeof part !== "object" || Array.isArray(part)) continue;
        if (["input_text", "text"].includes(part.type) && typeof part.text === "string") {
          texts.push(part.text);
        }
        if (["input_image", "image_url"].includes(part.type)) {
          let image = part.image_url;
          if (image && typeof image === "object") image = image.url;
          if (trimmed(image)) images.push(trimmed(image));
        }
      }
    }
  }
  return {
    prompt: texts.filter(function (t) { return trimmed(t); }).join("\n"),
    images: images,
  };
}

function responsesVideoText(ctx) {
  const artifact = ctx && ctx.artifacts && ctx.artifacts.video;
  const url = trimmed(artifact && artifact.url);
  if (!url) throw new Error("video artifact is unavailable");
  const escaped = url.replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
  return '<video controls src="' + escaped + '"></video>';
}

function parseOptionalBoolean(val, field) {
  if (typeof val === "boolean") return val;
  if (typeof val === "string") {
    const s = val.trim().toLowerCase();
    if (s === "true") return true;
    if (s === "false") return false;
  }
  throw new Error(field + " must be a boolean");
}

export function buildSubmitRequest(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  const model = trimmed(ctx.upstreamModel || ctx.model);
  const prompt = trimmed(req.prompt);
  const imageRef = resolveImageRef(req);
  if (!prompt && !imageRef) {
    throw new Error("field prompt is required");
  }
  const duration = parseRequestedDuration(req);
  const resolution = parseRequestedResolution(req, model);

  const body = {
    model: model,
    prompt: prompt,
    resolution: resolution.toLowerCase(),
    duration: duration,
    seconds: String(duration),
  };
  if (trimmed(req.size)) body.size = trimmed(req.size);
  const ratio = trimmed(req.ratio || req.aspect_ratio);
  if (ratio) body.aspect_ratio = ratio;
  if (imageRef) body.image = imageRef;
  if (req.audio !== undefined && req.audio !== null && req.audio !== "") {
    body.audio = parseOptionalBoolean(req.audio, "audio");
  } else if (req.generate_audio !== undefined && req.generate_audio !== null && req.generate_audio !== "") {
    body.audio = parseOptionalBoolean(req.generate_audio, "generate_audio");
  }
  if (trimmed(req.negative_prompt)) body.negative_prompt = trimmed(req.negative_prompt);
  if (req.seed !== undefined && req.seed !== null && req.seed !== "") {
    const seedNum = Number(req.seed);
    if (!Number.isSafeInteger(seedNum)) throw new Error("seed must be an integer");
    body.seed = seedNum;
  }
  if (trimmed(req.mode)) body.mode = trimmed(req.mode);

  return {
    url: resolveVideosApiBase(ctx.baseUrl) + "/videos",
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: "Bearer " + ctx.apiKey,
    },
    body: body,
  };
}

export function parseSubmitResponse(_ctx, resp) {
  const body = plainObject(resp && resp.body) || {};
  const nested = plainObject(body.data) || {};
  const taskId = trimmed(body.id || body.task_id || nested.id || nested.task_id);
  if (!taskId) throw new Error("task_id is empty");
  return { taskId: taskId, taskData: body };
}

export function extractUsage(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  const model = trimmed(ctx.upstreamModel || ctx.model);
  return {
    seconds: parseRequestedDuration(req),
    resolution: parseRequestedResolution(req, model),
  };
}

export function extractUsageOnComplete(task, _taskResult, body) {
  const obj = plainObject(body) || {};
  const data = plainObject(obj.data) || {};
  const model = trimmed((task && (task.upstreamModel || task.model)) || "");
  const allowed = allowedResolutionsForModel(model);
  const facts = {};

  for (const cand of [obj.seconds, obj.duration, obj.duration_seconds, data.seconds, data.duration, data.duration_seconds]) {
    if (cand === undefined || cand === null || cand === "") continue;
    const n = Number(cand);
    if (Number.isFinite(n) && n > 0 && n <= MAX_SETTLE_VIDEO_SECONDS) {
      facts.seconds = n;
      break;
    }
  }
  for (const cand of [obj.resolution, obj.size, data.resolution, data.size]) {
    if (cand === undefined || cand === null || cand === "") continue;
    const norm = normalizeResolutionToken(cand);
    if (norm && allowed.includes(norm)) {
      facts.resolution = norm;
      break;
    }
  }
  return facts;
}

export function buildQueryRequest(ctx) {
  return {
    url: resolveVideosApiBase(ctx.baseUrl) + "/videos/" + encodeURIComponent(ctx.taskId),
    method: "GET",
    headers: { Authorization: "Bearer " + ctx.apiKey },
  };
}

export function parseTaskResult(_ctx, body) {
  const obj = plainObject(body) || {};
  const data = plainObject(obj.data) || {};
  const rawStatus = trimmed(obj.status || data.status).toLowerCase();
  const statuses = {
    queued: "QUEUED",
    pending: "QUEUED",
    submitted: "QUEUED",
    processing: "IN_PROGRESS",
    in_progress: "IN_PROGRESS",
    running: "IN_PROGRESS",
    completed: "SUCCESS",
    succeeded: "SUCCESS",
    success: "SUCCESS",
    failed: "FAILURE",
    cancelled: "FAILURE",
    canceled: "FAILURE",
    error: "FAILURE",
  };
  const mapped = statuses[rawStatus];
  const result = { status: mapped || "UNKNOWN" };
  if (!mapped) {
    result.reason = "unrecognized status: " + rawStatus;
    return result;
  }
  const prog = Number(obj.progress !== undefined ? obj.progress : data.progress);
  if (Number.isFinite(prog) && prog > 0 && prog < 100) {
    result.progress = Math.floor(prog) + "%";
  }
  if (result.status === "FAILURE") {
    const errObj = plainObject(obj.error) || plainObject(data.error);
    result.reason = trimmed((errObj && errObj.message) || obj.message || data.message) || "task failed";
  }
  return result;
}

export function listArtifacts(task) {
  if (!task || task.status !== "SUCCESS") return [];
  return [{ key: "video", type: "video", mimeType: "video/mp4" }];
}

export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video") throw new Error("artifact_not_found");
  const directUrl = extractDirectVideoUrl(ctx.data != null ? ctx.data : ctx.task && ctx.task.data);
  if (directUrl) {
    return {
      url: directUrl,
      method: (ctx.clientRequest && ctx.clientRequest.method) || "GET",
      credentialless: true,
    };
  }
  return {
    url: resolveVideosApiBase(ctx.baseUrl) + "/videos/" + encodeURIComponent(ctx.upstreamTaskId) + "/content",
    method: (ctx.clientRequest && ctx.clientRequest.method) || "GET",
    headers: { Authorization: "Bearer " + ctx.apiKey },
  };
}

export const protocols = {
  openai_responses: {
    decodeRequest: function (ctx) {
      if (!ctx.body || ctx.body.kind !== "json") throw new Error("JSON body required");
      const req = plainObject(ctx.body.value);
      if (!req) throw new Error("request body must be an object");
      const model = trimmed(req.model || ctx.model);
      if (!model) throw new Error("model is required");
      const input = responsesInput(req);
      const prompt = input.prompt || trimmed(req.prompt);
      const images = [];
      for (const img of [req.image, req.image_url, req.first_frame, req.input_reference].concat(input.images)) {
        if (trimmed(img) && !images.includes(trimmed(img))) images.push(trimmed(img));
      }
      if (!prompt && images.length === 0) throw new Error("input is required");

      const requestBody = { model: model, prompt: prompt };
      if (images.length > 0) requestBody.image = normalizeImageRef(images[0]);
      if (req.duration !== undefined) requestBody.duration = req.duration;
      if (req.seconds !== undefined) requestBody.seconds = req.seconds;
      if (req.duration_seconds !== undefined) requestBody.duration_seconds = req.duration_seconds;
      if (req.resolution !== undefined) requestBody.resolution = req.resolution;
      if (req.size !== undefined) requestBody.size = req.size;
      if (req.ratio !== undefined) requestBody.ratio = req.ratio;
      if (req.aspect_ratio !== undefined) requestBody.aspect_ratio = req.aspect_ratio;
      if (req.audio !== undefined) requestBody.audio = req.audio;
      if (req.generate_audio !== undefined) requestBody.generate_audio = req.generate_audio;
      if (req.negative_prompt !== undefined) requestBody.negative_prompt = req.negative_prompt;
      if (req.seed !== undefined) requestBody.seed = req.seed;
      if (req.mode !== undefined) requestBody.mode = req.mode;

      parseRequestedDuration(requestBody);
      parseRequestedResolution(requestBody, model);

      return {
        kind: "submit",
        model: model,
        action: images.length > 0 ? "image_to_video" : "text_to_video",
        requestBody: requestBody,
      };
    },
    renderEvents: function (ctx, task, previousState) {
      const status = String(task.status || "UNKNOWN").toUpperCase();
      const value = Number(String(task.progress || "").replace("%", ""));
      const progress = Number.isFinite(value) && value >= 0 && value <= 100 ? value : null;
      const state = { status: status, progress: progress };
      if (status === "SUCCESS") {
        const text = responsesVideoText(ctx);
        const events = previousState && previousState.status === status ? [] : [{ type: "output", data: text }];
        return { events: events, state: state, done: true };
      }
      if (status === "FAILURE") {
        return {
          events: [{ type: "error", code: "task_failed", message: task.fail_reason || "task failed" }],
          state: state,
          done: true,
        };
      }
      if (previousState && previousState.status === status && previousState.progress === progress) {
        return { events: [], state: state, done: false };
      }
      const event = { type: "progress", message: status.toLowerCase() };
      if (progress !== null) event.progress = progress;
      return { events: [event], state: state, done: false };
    },
    renderFinal: function (ctx, _task) {
      return {
        output: [
          {
            type: "message",
            status: "completed",
            role: "assistant",
            content: [{ type: "output_text", text: responsesVideoText(ctx), annotations: [], logprobs: [] }],
          },
        ],
        metadata: { vendor: "chemcloud-video" },
      };
    },
  },
  openai_video: {
    decodeRequest: function (ctx) {
      const model = trimmed(ctx.model);
      if (!model) throw new Error("model is required");
      let req = {};
      if (ctx.body && ctx.body.kind === "json") {
        const src = plainObject(ctx.body.value);
        if (!src) throw new Error("JSON object required");
        req = Object.assign({}, src);
      } else if (ctx.body && (ctx.body.kind === "multipart" || ctx.body.kind === "form")) {
        const fields = ctx.body.fields || {};
        for (const name of Object.keys(fields)) {
          if (fields[name].length > 1) throw new Error(name + " must be provided once");
          req[name] = fields[name][0];
        }
        for (const file of ctx.body.files || []) {
          if (file.field === "input_reference" || file.field === "image" || file.field === "first_frame") {
            const mimeType = trimmed(file.mimeType).toLowerCase();
            req.image = {
              __fileRef: file.ref,
              encoding: "dataUrl",
              mimeType: /^image\/[a-z0-9.+-]+$/.test(mimeType) ? mimeType : "image/png",
              maxBytes: MAX_INPUT_IMAGE_BYTES,
            };
          } else {
            throw new Error("unexpected file field: " + file.field);
          }
        }
      } else {
        throw new Error("JSON or multipart body required");
      }

      const requestBody = Object.assign({}, req, { model: model });
      if (requestBody.audio !== undefined && requestBody.audio !== null && requestBody.audio !== "") {
        requestBody.audio = parseOptionalBoolean(requestBody.audio, "audio");
      }
      if (requestBody.generate_audio !== undefined && requestBody.generate_audio !== null && requestBody.generate_audio !== "") {
        requestBody.generate_audio = parseOptionalBoolean(requestBody.generate_audio, "generate_audio");
      }
      parseRequestedDuration(requestBody);
      parseRequestedResolution(requestBody, model);
      const imageRef = resolveImageRef(requestBody);
      if (!trimmed(requestBody.prompt) && !imageRef) {
        throw new Error("prompt is required");
      }
      return {
        kind: "submit",
        model: model,
        action: imageRef ? "image_to_video" : "text_to_video",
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
