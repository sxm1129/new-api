const THREE_D_MODELS = ["tripo-h3.1", "tripo-p1.0"];
const TTS_MODELS = ["cosyvoice-v3.5-flash", "qwen-audio-3.1-tts-plus", "qwen3-tts-flash"];
const ASR_MODELS = ["qwen3-asr-flash", "qwen-audio-3.1-asr-flash"];

const MAX_THREE_D_IMAGE_URLS = 8;
const MAX_THREE_D_COUNT = 128;
const MAX_TTS_BILLABLE_CHARS = 10000000;
const MAX_ASR_DURATION_SECONDS = 86400;
const MAX_ASR_TOKENS = 100000000;
const CJK_WEIGHTED_CHAR_RE = /[\u2E80-\u9FFF\uF900-\uFAFF\uFE30-\uFE4F\uFF00-\uFFEF]/;
const ALLOWED_ASR_RESPONSE_FORMATS = ["json", "verbose_json", "text", "srt", "vtt"];

const MIME_TO_ASR_FORMAT = {
  "audio/mpeg": "mp3",
  "audio/mp3": "mp3",
  "audio/wav": "wav",
  "audio/x-wav": "wav",
  "audio/wave": "wav",
  "audio/mp4": "m4a",
  "audio/m4a": "m4a",
  "audio/x-m4a": "m4a",
  "audio/flac": "flac",
  "audio/x-flac": "flac",
  "audio/ogg": "ogg",
  "audio/opus": "opus",
  "audio/webm": "webm",
  "audio/aac": "aac",
  "audio/amr": "amr",
  "video/mp4": "mp4",
  "video/webm": "webm",
};

const EXT_TO_ASR_MIME = {
  mp3: "audio/mpeg",
  wav: "audio/wav",
  m4a: "audio/mp4",
  mp4: "audio/mp4",
  flac: "audio/flac",
  ogg: "audio/ogg",
  opus: "audio/opus",
  webm: "audio/webm",
  aac: "audio/aac",
  amr: "audio/amr",
};

const THREE_D_COUNT_SCHEMA = {
  type: "number",
  unit: "count",
  unitLabel: { en: "model", zh: "个", "zh-TW": "個" },
  description: { en: "3D model generation unit price", zh: "3D 模型生成单价" },
};

export const meta = {
  apiVersion: 1,
  key: "dashscope-extra",
  name: "DashScope Extra",
  description: {
    en: "Aliyun DashScope TTS, ASR, and Tripo 3D generation extension",
    zh: "阿里云百炼语音合成、语音识别与 Tripo 3D 生成扩展",
  },
  version: "1.0.0",
  author: { name: "QuantumNous" },
  baseUrl: "https://dashscope.aliyuncs.com",
  models: THREE_D_MODELS,
  fetchMode: "per_task",
  routes: [
    { method: "POST", path: "/v1/3d/generations", type: "submit", decode: "create3DTask", render: "taskCreated" },
    { method: "GET", path: "/v1/3d/jobs/:task_id", type: "query", render: "taskStatus" },
  ],
  relay: [
    {
      incoming_path: "/v1/audio/speech",
      upstream_path: "/api/v1/services/aigc/multimodal-generation/generation",
      converter: "plugin",
      models: TTS_MODELS,
      // Use signRequest so Authorization is attached only on same-origin DashScope requests
      // and never leaked to pre-signed Aliyun OSS audio download URLs on chained GET steps.
      auth: { type: "none" },
    },
    {
      incoming_path: "/v1/audio/transcriptions",
      upstream_path: "/compatible-mode/v1/chat/completions",
      converter: "plugin",
      models: ASR_MODELS,
      auth: { type: "none" },
    },
  ],
  usageSchema: {
    count: THREE_D_COUNT_SCHEMA,
  },
};

const DASHSCOPE_VOICE_MAP = {
  alloy: "Cherry",
  nova: "Cherry",
  shimmer: "Cherry",
  echo: "Ethan",
  fable: "Ethan",
  onyx: "Ethan",
  hugo: "Ethan",
  longxiaochun: "Cherry",
  longlaotie: "Ethan",
  longshu: "Ethan",
  longshuo: "Ethan",
  longjing: "Cherry",
  longmiao: "Cherry",
  longyue: "Cherry",
};

const OPENAI_PRESET_VOICES = ["alloy", "ash", "ballad", "cedar", "coral", "echo", "fable", "marin", "nova", "onyx", "sage", "shimmer", "verse"];

const AUDIO_CONTENT_TYPE_BY_FORMAT = {
  mp3: "audio/mpeg",
  wav: "audio/wav",
  opus: "audio/opus",
  flac: "audio/flac",
  aac: "audio/aac",
  pcm: "audio/pcm",
};

const SUPPORTED_DATA_IMAGE_RE = /^data:image\/(?:png|jpe?g|webp);base64,/i;
const UNSUPPORTED_MEDIA_EXT_RE = /\.(?:svg|gif|bmp|tiff?|ico|pdf|mp4|mov|avi|mkv|webm|mp3|wav|ogg|flac|m4a|glb|gltf|obj|fbx|stl|zip|tar|gz|json|txt|csv)$/i;

function trimmed(value) {
  return typeof value === "string" ? value.trim() : "";
}

function plainObject(value) {
  return value && typeof value === "object" && !Array.isArray(value) ? value : null;
}

function parseJsonBody(raw) {
  if (plainObject(raw)) return raw;
  if (typeof raw === "string" && raw.trim()) {
    try {
      return plainObject(JSON.parse(raw));
    } catch (e) {
      return null;
    }
  }
  return null;
}

function getHeaderCI(headers, name) {
  const obj = plainObject(headers);
  if (!obj) return "";
  const lower = name.toLowerCase();
  for (const key of Object.keys(obj)) {
    if (key.toLowerCase() === lower) return String(obj[key] || "");
  }
  return "";
}

/**
 * Extracts normalized "scheme://host:port" origin without relying on global URL.
 */
function normalizedOrigin(rawUrl) {
  const match = /^(https?):\/\/([^/?#\s]+)(?:[/?#]|$)/i.exec(trimmed(rawUrl));
  if (!match) return "";
  const scheme = match[1].toLowerCase();
  let authority = match[2].toLowerCase();
  const atIdx = authority.lastIndexOf("@");
  if (atIdx >= 0) authority = authority.slice(atIdx + 1);
  if (scheme === "https" && authority.endsWith(":443")) {
    authority = authority.slice(0, -4);
  } else if (scheme === "http" && authority.endsWith(":80")) {
    authority = authority.slice(0, -3);
  }
  return scheme + "://" + authority;
}

/**
 * Counts DashScope Qwen-Audio-TTS billable characters: 1 CJK/fullwidth character = 2,
 * ASCII/other Unicode code points = 1, including optional instruction text.
 */
function estimateWeightedTtsChars(text, instruction) {
  const countWeighted = function (raw) {
    if (typeof raw !== "string" || !raw) return 0;
    let total = 0;
    for (const ch of Array.from(raw)) {
      total += CJK_WEIGHTED_CHAR_RE.test(ch) ? 2 : 1;
    }
    return total;
  };
  const total = countWeighted(text) + countWeighted(instruction);
  return total > 0 ? Math.min(total, MAX_TTS_BILLABLE_CHARS) : 0;
}

/**
 * Validates and normalizes chained audio download URLs on DashScope / Aliyun OSS
 * host suffixes to prevent SSRF via untrusted upstream URLs.
 * Accepts https:// (default or :443) and http:// (default or :80), rejects
 * credentials, backslashes, IP literals, fragments, whitespace/control chars,
 * non-standard ports, and disallowed schemes/domains, and upgrades validated
 * http:// URLs (stripping :80) to https:// so OSS pre-signed downloads stay
 * TLS-encrypted while preserving the Aliyun OSS signature.
 */
function normalizeAndValidateDashScopeAudioUrl(rawUrl) {
  const s = trimmed(rawUrl);
  if (!s || /[\s\\]/.test(s)) return "";
  for (let i = 0; i < s.length; i++) {
    const code = s.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return "";
  }
  const match = /^(https?):\/\/([^/?#\s]+)([/?#].*)?$/i.exec(s);
  if (!match) return "";
  const scheme = match[1].toLowerCase();
  const authority = match[2];
  const rest = match[3] || "";
  if (!authority || authority.indexOf("@") >= 0) return "";
  if (rest.indexOf("#") >= 0) return "";
  let host = authority.toLowerCase();
  if (host.charAt(0) === "[") return "";
  const colon = host.indexOf(":");
  if (colon >= 0) {
    if (host.indexOf(":", colon + 1) >= 0) return "";
    const port = host.slice(colon + 1);
    if (scheme === "https" && port !== "443") return "";
    if (scheme === "http" && port !== "80") return "";
    host = host.slice(0, colon);
  }
  if (!/^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$/.test(host)) {
    return "";
  }
  if (/^\d+(?:\.\d+)+$/.test(host)) {
    return "";
  }
  if (!host.endsWith(".aliyuncs.com") && !host.endsWith(".dashscope.aliyuncs.com")) {
    return "";
  }
  return "https://" + host + rest;
}

function formatSubtitleTimestamp(totalSeconds, separator) {
  const safe = Number.isFinite(totalSeconds) && totalSeconds > 0 ? totalSeconds : 0;
  const totalMs = Math.round(safe * 1000);
  const ms = totalMs % 1000;
  const totalSec = Math.floor(totalMs / 1000);
  const sec = totalSec % 60;
  const totalMin = Math.floor(totalSec / 60);
  const min = totalMin % 60;
  const hr = Math.floor(totalMin / 60);
  const pad2 = function (n) {
    return n < 10 ? "0" + n : String(n);
  };
  const pad3 = function (n) {
    return n < 10 ? "00" + n : n < 100 ? "0" + n : String(n);
  };
  return pad2(hr) + ":" + pad2(min) + ":" + pad2(sec) + separator + pad3(ms);
}

function extractUpstreamBillableChars(parsed, output) {
  const topUsage = plainObject(parsed && parsed.usage);
  const outUsage = plainObject(output && output.usage);
  for (const cand of [topUsage && topUsage.characters, outUsage && outUsage.characters]) {
    if (typeof cand !== "number" && typeof cand !== "string") continue;
    if (typeof cand === "string" && !cand.trim()) continue;
    const n = Number(cand);
    if (Number.isFinite(n) && n > 0) {
      return Math.min(Math.ceil(n), MAX_TTS_BILLABLE_CHARS);
    }
  }
  return 0;
}

function dashscopeApiV1Base(baseUrl) {
  const base = trimmed(baseUrl || meta.baseUrl).replace(/\/+$/, "");
  if (base.indexOf("/compatible-mode/v1") >= 0) {
    return base.replace("/compatible-mode/v1", "/api/v1");
  }
  if (base.endsWith("/api/v1")) return base;
  return base.replace(/\/v1$/, "") + "/api/v1";
}

/**
 * Attaches DashScope Bearer authorization strictly to requests targeting the channel's
 * own origin. Chained GET downloads to external Aliyun OSS pre-signed URLs receive no
 * Authorization header, avoiding both credential leakage and OSS HTTP 400 errors.
 */
export function signRequest(ctx, request) {
  const apiKey = trimmed(ctx && ctx.apiKey);
  if (!apiKey) return {};
  const baseOrigin = normalizedOrigin((ctx && ctx.baseUrl) || meta.baseUrl);
  const reqOrigin = normalizedOrigin(request && request.url);
  if (baseOrigin && reqOrigin && baseOrigin === reqOrigin) {
    return { headers: { Authorization: "Bearer " + apiKey } };
  }
  return {};
}

function convertTtsRequest(modelName, body) {
  const effectiveModelName = trimmed(modelName);
  if (!effectiveModelName) throw new Error("model is required");

  const text = trimmed(body.input !== undefined ? body.input : body.text);
  if (!text) throw new Error("input is required");

  const responseFormat = trimmed(body.response_format || "mp3").toLowerCase() || "mp3";
  const rawVoice = trimmed(body.voice);

  const isCosyVoiceModel = /cosyvoice/i.test(effectiveModelName);
  const isQwenVcModel = /(?:^|-)vc(?:-|$)/i.test(effectiveModelName) || /^qwen3?-tts-vc/i.test(effectiveModelName);
  const isCosyVoiceCloned = /^cosyvoice-/i.test(rawVoice);
  const isQwenCloned = /^(?:qwen-tts-vc-|qwen3-tts-vc-)/i.test(rawVoice);

  // Never allow a voice prefix to silently hijack the upstream model to a different tier.
  if (isCosyVoiceCloned && !isCosyVoiceModel) {
    throw new Error("Voice '" + rawVoice + "' requires a CosyVoice model");
  }
  if (isQwenCloned && !isQwenVcModel) {
    throw new Error("Voice '" + rawVoice + "' requires a Qwen TTS VC model");
  }

  // 1. Qwen-Audio TTS (e.g. qwen-audio-3.1-tts-plus)
  if (/^qwen-audio-/i.test(effectiveModelName)) {
    const defaultVoice = "longanhuan_v3.1";
    let resolvedVoice = defaultVoice;
    if (rawVoice) {
      resolvedVoice = OPENAI_PRESET_VOICES.includes(rawVoice.toLowerCase()) ? defaultVoice : rawVoice;
    }
    const qwenAudioInput = {
      text: text,
      voice: resolvedVoice,
      format: responseFormat,
    };
    if (body.speed !== undefined && body.speed !== null) qwenAudioInput.rate = body.speed;
    else if (body.rate !== undefined && body.rate !== null) qwenAudioInput.rate = body.rate;
    const rawInstruction = body.instruction !== undefined ? body.instruction : body.instructions;
    if (typeof rawInstruction === "string" && rawInstruction.trim()) {
      qwenAudioInput.instruction = rawInstruction.trim();
    }
    const qwenAudioOptional = [
      "sample_rate",
      "bit_rate",
      "volume",
      "pitch",
      "enable_ssml",
      "seed",
      "language_type",
      "language_hints",
      "enable_markdown_filter",
      "hot_fix",
      "enable_aigc_tag",
      "aigc_propagator",
      "aigc_propagate_id",
    ];
    for (const key of qwenAudioOptional) {
      if (body[key] !== undefined && body[key] !== null) {
        qwenAudioInput[key] = body[key];
      }
    }
    const fallbackChars = estimateWeightedTtsChars(text, qwenAudioInput.instruction);
    return {
      method: "POST",
      path: "/api/v1/services/audio/tts/SpeechSynthesizer",
      body: { model: effectiveModelName, input: qwenAudioInput },
      state: { kind: "tts", step: "submit", format: responseFormat, isQwenAudio: true, fallbackChars: fallbackChars },
    };
  }

  let mappedVoice = "Cherry";
  if (rawVoice) {
    const lowerVoice = rawVoice.toLowerCase();
    mappedVoice = Object.prototype.hasOwnProperty.call(DASHSCOPE_VOICE_MAP, lowerVoice) ? DASHSCOPE_VOICE_MAP[lowerVoice] : rawVoice;
  }

  // 2. CosyVoice models stay strictly bound to the requested/mapped CosyVoice model on SpeechSynthesizer
  if (isCosyVoiceModel) {
    const isCosyVoiceV35 = /^cosyvoice-v3\.5(?:[-_.]|$)/i.test(effectiveModelName);
    if (isCosyVoiceV35 && (!rawVoice || OPENAI_PRESET_VOICES.includes(rawVoice.toLowerCase()))) {
      throw new Error("Model '" + effectiveModelName + "' requires a custom voice ID; empty or OpenAI preset voices are not supported");
    }
    const cosyVoice = rawVoice && !OPENAI_PRESET_VOICES.includes(rawVoice.toLowerCase()) ? rawVoice : mappedVoice;
    const parameters = {
      text_type: "PlainText",
      voice: cosyVoice,
      format: responseFormat,
    };
    if (body.speed !== undefined && body.speed !== null) parameters.rate = body.speed;
    return {
      method: "POST",
      path: "/api/v1/services/audio/tts/SpeechSynthesizer",
      body: {
        model: effectiveModelName,
        input: {
          text: text,
          voice: cosyVoice,
          format: responseFormat,
        },
        parameters: parameters,
      },
      state: { kind: "tts", step: "submit", format: responseFormat },
    };
  }

  // 3. Qwen-TTS voice cloning (strictly bound to requested/mapped VC model)
  if (isQwenVcModel) {
    const inputObj = { text: text, voice: mappedVoice };
    if (typeof body.instructions === "string" && body.instructions.trim()) {
      inputObj.instructions = body.instructions.trim();
    }
    return {
      method: "POST",
      path: "/api/v1/services/aigc/multimodal-generation/generation",
      body: { model: effectiveModelName, input: inputObj },
      state: { kind: "tts", step: "submit", format: responseFormat },
    };
  }

  // 4. Standard system voices (strictly bound to requested/mapped model on multimodal-generation)
  const stdInput = { text: text, voice: mappedVoice };
  if (typeof body.instructions === "string" && body.instructions.trim()) {
    stdInput.instructions = body.instructions.trim();
  }
  if (typeof body.language_type === "string" && body.language_type.trim()) {
    stdInput.language_type = body.language_type.trim();
  }
  return {
    method: "POST",
    path: "/api/v1/services/aigc/multimodal-generation/generation",
    body: { model: effectiveModelName, input: stdInput },
    state: { kind: "tts", step: "submit", format: responseFormat },
  };
}

function normalizeAsrAudioMime(file) {
  const rawMime = trimmed(file && (file.contentType || file.mimeType))
    .split(";")[0]
    .trim()
    .toLowerCase();
  if (rawMime && rawMime !== "application/octet-stream" && /^[a-z0-9.+-]+\/[a-z0-9.+-]+$/.test(rawMime)) {
    return rawMime;
  }
  const filename = trimmed(file && file.filename).toLowerCase();
  const dot = filename.lastIndexOf(".");
  if (dot >= 0 && dot < filename.length - 1) {
    const ext = filename.slice(dot + 1);
    if (Object.prototype.hasOwnProperty.call(EXT_TO_ASR_MIME, ext)) {
      return EXT_TO_ASR_MIME[ext];
    }
  }
  return "audio/mpeg";
}

function resolveAsrFormat(mime) {
  if (Object.prototype.hasOwnProperty.call(MIME_TO_ASR_FORMAT, mime)) {
    return MIME_TO_ASR_FORMAT[mime];
  }
  const slash = mime.indexOf("/");
  if (slash >= 0) {
    const sub = mime.slice(slash + 1).replace(/^x-/, "");
    if (sub) return sub;
  }
  return "mp3";
}

function parseLanguageHints(rawHints, fallbackLang) {
  const hints = [];
  if (typeof rawHints === "string") {
    const trimmedRaw = rawHints.trim();
    if (trimmedRaw.startsWith("[")) {
      try {
        const arr = JSON.parse(trimmedRaw);
        if (Array.isArray(arr)) {
          for (const item of arr) {
            if (typeof item === "string" && item.trim()) hints.push(item.trim());
          }
        }
      } catch (e) {
        // Fallback to comma-splitting below
      }
    }
    if (hints.length === 0) {
      for (const part of trimmedRaw.split(",")) {
        if (part.trim()) hints.push(part.trim());
      }
    }
  } else if (Array.isArray(rawHints)) {
    for (const item of rawHints) {
      if (typeof item === "string" && item.trim()) hints.push(item.trim());
    }
  }
  if (hints.length > 0) return hints;
  if (fallbackLang) return [fallbackLang];
  return [];
}

function convertAsrRequest(modelName, req) {
  const form = req && req.form;
  if (!form || !Array.isArray(form.files) || form.files.length === 0) {
    throw new Error("Multipart audio file is required for transcription");
  }
  const rawFields = plainObject(form.fields) || {};
  const fields = {};
  for (const key of Object.keys(rawFields)) {
    const val = rawFields[key];
    fields[key] = Array.isArray(val) ? val[0] : val;
  }

  let targetFile = null;
  let targetFrom = "";
  const seen = {};
  for (const file of form.files) {
    if (!file || typeof file.field !== "string") continue;
    const idx = seen[file.field] || 0;
    seen[file.field] = idx + 1;
    if (file.field === "file" || file.field === "audio") {
      targetFile = file;
      targetFrom = idx === 0 ? file.field : file.field + "#" + idx;
      break;
    }
  }
  if (!targetFile) {
    throw new Error("Multipart audio field 'file' is required");
  }

  const effectiveModel = trimmed(modelName || fields.model) || "qwen3-asr-flash";
  const responseFormat = trimmed(fields.response_format || "json").toLowerCase() || "json";
  if (!ALLOWED_ASR_RESPONSE_FORMATS.includes(responseFormat)) {
    throw new Error("Unsupported response_format: " + responseFormat);
  }

  const language = trimmed(fields.language);

  // 1. Qwen-Audio-ASR (e.g. qwen-audio-3.1-asr-flash) uses DashScope native
  // multimodal-generation with input.messages, parameters.format, and token billing.
  if (/^qwen-audio-/i.test(effectiveModel)) {
    const mime = normalizeAsrAudioMime(targetFile);
    const format = resolveAsrFormat(mime);
    const messages = [];
    const prompt = trimmed(fields.prompt);
    if (prompt) {
      messages.push({
        role: "user",
        content: [{ type: "input_text", text: prompt }],
      });
    }
    messages.push({
      role: "user",
      content: [
        {
          type: "input_audio",
          input_audio: {
            data: { $file: targetFrom, encoding: "dataUrl", mimeType: mime },
          },
        },
      ],
    });

    const parameters = { format: format };
    const hints = parseLanguageHints(fields.language_hints, language);
    if (hints.length > 0) {
      parameters.language_hints = hints;
    }
    for (const optKey of ["sample_rate", "speaker_diarization_enabled", "keep_dialect", "vocabulary_id", "vocabulary"]) {
      const rawVal = fields[optKey];
      if (rawVal === undefined || rawVal === null) continue;
      if (typeof rawVal === "string") {
        const s = rawVal.trim();
        if (!s) continue;
        if (optKey === "sample_rate") {
          const n = Number(s);
          if (Number.isInteger(n) && n > 0) parameters[optKey] = n;
        } else if (optKey === "speaker_diarization_enabled" || optKey === "keep_dialect") {
          if (s.toLowerCase() === "true") parameters[optKey] = true;
          else if (s.toLowerCase() === "false") parameters[optKey] = false;
        } else {
          parameters[optKey] = s;
        }
      } else {
        parameters[optKey] = rawVal;
      }
    }

    return {
      method: "POST",
      path: "/api/v1/services/aigc/multimodal-generation/generation",
      body: {
        model: effectiveModel,
        input: { messages: messages },
        parameters: parameters,
      },
      state: {
        kind: "asr",
        isQwenAudio: true,
        responseFormat: responseFormat,
      },
    };
  }

  // 2. Legacy Qwen3-ASR (e.g. qwen3-asr-flash) uses compatible-mode chat completions.
  const asrOptions = { enable_itn: false };
  if (language) asrOptions.language = language;

  return {
    method: "POST",
    path: "/compatible-mode/v1/chat/completions",
    body: {
      model: effectiveModel,
      messages: [
        {
          role: "user",
          content: [
            {
              type: "input_audio",
              input_audio: {
                data: { $file: targetFrom, encoding: "dataUrl" },
              },
            },
          ],
        },
      ],
      stream: false,
      asr_options: asrOptions,
    },
    state: {
      kind: "asr",
      responseFormat: responseFormat,
    },
  };
}

export function convertRequest(ctx, req) {
  const path = trimmed((ctx && ctx.path) || (req && req.path));
  if (path === "/v1/audio/transcriptions") {
    return convertAsrRequest(trimmed(req && req.model), req);
  }
  if (path === "/v1/audio/speech") {
    const body = parseJsonBody(req && req.body) || {};
    const modelName = trimmed((req && req.model) || body.model);
    return convertTtsRequest(modelName, body);
  }
  throw new Error("Unsupported relay endpoint: " + path);
}

function resolveExplicitAsrSeconds(raw, message) {
  const usage = plainObject(raw && raw.usage) || {};
  const candidates = [usage.audio_duration, usage.seconds, usage.duration, usage.input_audio_seconds, raw && raw.duration];
  if (Array.isArray(message && message.annotations)) {
    for (const ann of message.annotations) {
      const obj = plainObject(ann);
      if (obj && obj.type === "audio_info") {
        candidates.push(obj.duration, obj.audio_duration, obj.seconds);
      }
    }
  }
  for (const cand of candidates) {
    if (typeof cand !== "number" && typeof cand !== "string") continue;
    if (typeof cand === "string" && !cand.trim()) continue;
    const n = Number(cand);
    if (Number.isFinite(n) && n > 0 && n <= MAX_ASR_DURATION_SECONDS) return n;
  }
  return null;
}

function resolveExplicitAsrTokens(raw) {
  const usage = plainObject(raw && raw.usage);
  if (!usage) return null;
  const parseNonNegInt = function (v) {
    if (typeof v !== "number" && (typeof v !== "string" || !v.trim())) return null;
    const n = Number(v);
    if (!Number.isFinite(n) || n < 0 || !Number.isInteger(n)) return null;
    return Math.min(n, MAX_ASR_TOKENS);
  };
  const inputTokens = parseNonNegInt(usage.input_tokens !== undefined ? usage.input_tokens : usage.prompt_tokens);
  const outputTokens = parseNonNegInt(usage.output_tokens !== undefined ? usage.output_tokens : usage.completion_tokens);
  const totalTokens = parseNonNegInt(usage.total_tokens);
  if (inputTokens === null && outputTokens === null && totalTokens === null) return null;
  const inTok = inputTokens !== null ? inputTokens : 0;
  const outTok = outputTokens !== null ? outputTokens : 0;
  const sum = inTok + outTok;
  if (sum <= 0 && (totalTokens === null || totalTokens <= 0)) return null;
  if (sum > 0) {
    return { inputTokens: inTok, outputTokens: outTok, totalTokens: sum };
  }
  return { inputTokens: totalTokens, outputTokens: 0, totalTokens: totalTokens };
}

function convertAsrResponse(res, st) {
  const raw = parseJsonBody(res && res.body);
  if (!raw) {
    return { error: { status: 502, message: "Invalid DashScope ASR response payload" } };
  }

  let text = "";
  let language = "";
  let message = null;
  let segments = null;
  let hasTranscript = false;
  const outputObj = plainObject(raw.output);
  if (outputObj && typeof outputObj.text === "string") {
    // DashScope Qwen-Audio-ASR ({ output: { text, sentences? }, usage: { input_tokens, output_tokens, duration } })
    hasTranscript = true;
    text = outputObj.text;
    language = trimmed(outputObj.language);
    if (Array.isArray(outputObj.sentences)) {
      segments = outputObj.sentences.map(function (s, idx) {
        const sObj = plainObject(s) || {};
        return {
          id: typeof sObj.sentence_id === "number" ? sObj.sentence_id : idx,
          start: typeof sObj.begin_time === "number" ? sObj.begin_time / 1000 : 0,
          end: typeof sObj.end_time === "number" ? sObj.end_time / 1000 : 0,
          text: typeof sObj.text === "string" ? sObj.text : "",
        };
      });
    }
  } else if (Array.isArray(raw.choices) && raw.choices.length > 0) {
    message = plainObject(raw.choices[0] && raw.choices[0].message) || {};
    const content = message.content;
    if (typeof content === "string") {
      hasTranscript = true;
      text = content;
    } else if (Array.isArray(content)) {
      hasTranscript = true;
      const parts = [];
      for (const part of content) {
        if (typeof part === "string") parts.push(part);
        else if (plainObject(part) && typeof part.text === "string") parts.push(part.text);
      }
      text = parts.join("");
    }
    if (Array.isArray(message.annotations)) {
      for (const ann of message.annotations) {
        const obj = plainObject(ann);
        if (obj && obj.type === "audio_info" && trimmed(obj.language)) {
          language = trimmed(obj.language);
          break;
        }
      }
    }
  } else if (typeof raw.text === "string") {
    hasTranscript = true;
    text = raw.text;
    language = trimmed(raw.language);
  }
  if (!hasTranscript) {
    return { error: { status: 502, message: trimmed(raw.message || raw.code) || "DashScope ASR response missing transcript" } };
  }

  const isQwenAudio = Boolean(st && st.isQwenAudio);
  const tokenUsage = isQwenAudio ? resolveExplicitAsrTokens(raw) : null;
  const seconds = resolveExplicitAsrSeconds(raw, message);
  const responseFormat = trimmed(st && st.responseFormat).toLowerCase() || "json";

  let billingHeaders;
  if (tokenUsage) {
    billingHeaders = {
      "X-New-API-STT-Input-Tokens": String(tokenUsage.inputTokens),
      "X-New-API-STT-Output-Tokens": String(tokenUsage.outputTokens),
    };
  } else if (seconds !== null) {
    billingHeaders = { "X-New-API-STT-Duration-Seconds": String(seconds) };
  }

  if (responseFormat === "text") {
    const out = {
      body: text,
      contentType: "text/plain; charset=utf-8",
    };
    if (billingHeaders) out.headers = billingHeaders;
    return out;
  }
  if (responseFormat === "srt") {
    const endSec = seconds !== null ? seconds : 1;
    let body;
    if (segments && segments.length > 0) {
      body = segments
        .map(function (seg, i) {
          return (
            String(i + 1) +
            "\n" +
            formatSubtitleTimestamp(seg.start, ",") +
            " --> " +
            formatSubtitleTimestamp(seg.end, ",") +
            "\n" +
            seg.text +
            "\n"
          );
        })
        .join("\n");
    } else {
      body = "1\n" + formatSubtitleTimestamp(0, ",") + " --> " + formatSubtitleTimestamp(endSec, ",") + "\n" + text + "\n";
    }
    const out = {
      body: body,
      contentType: "text/plain; charset=utf-8",
    };
    if (billingHeaders) out.headers = billingHeaders;
    return out;
  }
  if (responseFormat === "vtt") {
    const endSec = seconds !== null ? seconds : 1;
    let body;
    if (segments && segments.length > 0) {
      body =
        "WEBVTT\n\n" +
        segments
          .map(function (seg) {
            return formatSubtitleTimestamp(seg.start, ".") + " --> " + formatSubtitleTimestamp(seg.end, ".") + "\n" + seg.text + "\n";
          })
          .join("\n");
    } else {
      body = "WEBVTT\n\n" + formatSubtitleTimestamp(0, ".") + " --> " + formatSubtitleTimestamp(endSec, ".") + "\n" + text + "\n";
    }
    const out = {
      body: body,
      contentType: "text/vtt; charset=utf-8",
    };
    if (billingHeaders) out.headers = billingHeaders;
    return out;
  }

  const out = { text: text };
  if (responseFormat === "verbose_json") {
    out.task = "transcribe";
  }
  if (language) out.language = language;
  if (seconds !== null) {
    out.duration = seconds;
  }
  if (tokenUsage) {
    out.usage = {
      type: "tokens",
      input_tokens: tokenUsage.inputTokens,
      output_tokens: tokenUsage.outputTokens,
      total_tokens: tokenUsage.totalTokens,
    };
  } else if (seconds !== null) {
    out.usage = {
      type: "duration",
      seconds: seconds,
    };
  }
  if (responseFormat === "verbose_json") {
    if (segments) {
      out.segments = segments;
    } else {
      out.segments = text ? [{ id: 0, start: 0, end: seconds !== null ? seconds : 0, text: text }] : [];
    }
  }
  const resp = {
    body: out,
    contentType: "application/json",
  };
  if (tokenUsage && billingHeaders) {
    resp.headers = billingHeaders;
  }
  return resp;
}

function convertTtsResponse(res, st) {
  const format = trimmed(st.format || "mp3").toLowerCase();
  const fallbackCT = AUDIO_CONTENT_TYPE_BY_FORMAT[format] || "audio/mpeg";
  const upstreamCT = trimmed(getHeaderCI(res && res.headers, "content-type"))
    .split(";")[0]
    .toLowerCase();
  const resolvedCT = upstreamCT.startsWith("audio/") ? upstreamCT : fallbackCT;

  if (st.step === "download") {
    const b64 = trimmed(res && res.bodyBase64);
    if (!b64) {
      return { error: { status: 502, message: "Upstream returned empty audio download" } };
    }
    const out = { bodyBase64: b64, contentType: resolvedCT };
    const chars = Number(st.billableChars || 0);
    if (Number.isInteger(chars) && chars > 0 && chars <= MAX_TTS_BILLABLE_CHARS) {
      out.headers = { "X-New-API-TTS-Billable-Chars": String(chars) };
    }
    return out;
  }

  // Direct binary response (if DashScope returned audio bytes directly)
  if (trimmed(res && res.bodyBase64)) {
    const out = { bodyBase64: trimmed(res.bodyBase64), contentType: resolvedCT };
    const fallbackChars = st.isQwenAudio ? Number(st.fallbackChars || 0) : 0;
    if (Number.isInteger(fallbackChars) && fallbackChars > 0 && fallbackChars <= MAX_TTS_BILLABLE_CHARS) {
      out.headers = { "X-New-API-TTS-Billable-Chars": String(fallbackChars) };
    }
    return out;
  }

  // Standard DashScope JSON envelope containing output.audio.url (and optionally empty output.audio.data)
  const parsed = parseJsonBody(res && res.body);
  if (!parsed) {
    return { error: { status: 502, message: "Invalid DashScope TTS response payload" } };
  }
  const output = plainObject(parsed.output) || {};
  const audioObj = plainObject(output.audio) || {};
  let billableChars = extractUpstreamBillableChars(parsed, output);
  if (billableChars <= 0 && st.isQwenAudio) {
    const fallbackChars = Number(st.fallbackChars || 0);
    if (Number.isInteger(fallbackChars) && fallbackChars > 0) {
      billableChars = Math.min(fallbackChars, MAX_TTS_BILLABLE_CHARS);
    }
  }

  const rawAudioUrl = trimmed(audioObj.url || output.audio_url || parsed.audio_url);
  if (!rawAudioUrl) {
    const inlineAudioB64 = trimmed(audioObj.data);
    if (inlineAudioB64) {
      const out = { bodyBase64: inlineAudioB64, contentType: fallbackCT };
      if (billableChars > 0) {
        out.headers = { "X-New-API-TTS-Billable-Chars": String(billableChars) };
      }
      return out;
    }
    const errMsg = trimmed(parsed.message || parsed.code) || "DashScope TTS response missing audio url";
    return { error: { status: 502, message: errMsg } };
  }
  const audioUrl = normalizeAndValidateDashScopeAudioUrl(rawAudioUrl);
  if (!audioUrl) {
    return { error: { status: 502, message: "Upstream returned disallowed audio download URL" } };
  }

  const nextState = {
    kind: "tts",
    step: "download",
    format: format,
  };
  if (billableChars > 0) {
    nextState.billableChars = billableChars;
  }
  return {
    next: {
      method: "GET",
      url: audioUrl,
    },
    state: nextState,
  };
}

export function convertResponse(ctx, res) {
  const status = Number((res && res.status) || 0);
  const st = plainObject(ctx && ctx.state) || {};

  if (status < 200 || status >= 300) {
    const errBody = parseJsonBody(res && res.body);
    const errObj = plainObject(errBody && errBody.error);
    const msg =
      trimmed(errObj && errObj.message) ||
      trimmed(errBody && errBody.message) ||
      trimmed(errBody && errBody.code) ||
      (typeof (res && res.body) === "string" ? res.body.slice(0, 300) : "") ||
      "DashScope upstream request failed";
    return {
      error: {
        status: status >= 400 ? status : 502,
        message: msg,
      },
    };
  }

  if (st.kind === "asr") {
    return convertAsrResponse(res, st);
  }
  return convertTtsResponse(res, st);
}

export function convertStreamEvent(_ctx, _event) {
  return { error: { status: 400, message: "Streaming is not supported for this endpoint" } };
}

// ── Task Part (DashScope Tripo 3D: tripo-h3.1, tripo-p1.0) ────────────────────

function assertSupported3DImageInput(rawUrl, param) {
  const s = trimmed(rawUrl);
  if (!s) throw new Error(param + " must be a non-empty image URL or data URI");
  if (/^data:/i.test(s)) {
    if (!SUPPORTED_DATA_IMAGE_RE.test(s)) {
      throw new Error("Unsupported reference image format in " + param + ". Supported formats: PNG, JPEG, WEBP.");
    }
    return;
  }
  if (!/^https?:\/\//i.test(s)) {
    throw new Error(param + " must be an HTTP(S) URL or supported data URI");
  }
  const cleanPath = s.split(/[?#]/)[0] || "";
  if (UNSUPPORTED_MEDIA_EXT_RE.test(cleanPath)) {
    throw new Error("Unsupported reference image format in " + param + ". Supported formats: PNG, JPEG, WEBP.");
  }
}

function normalize3DInput(req) {
  const nestedInput = plainObject(req.input) || {};
  const input = Object.assign({}, nestedInput);

  if (input.prompt === undefined && typeof req.prompt === "string" && req.prompt.trim()) {
    input.prompt = req.prompt.trim();
  }
  if (input.image_url === undefined && typeof req.image_url === "string" && req.image_url.trim()) {
    input.image_url = req.image_url.trim();
  }
  if (input.image_urls === undefined && Array.isArray(req.image_urls)) {
    input.image_urls = req.image_urls;
  }

  if (input.image_url !== undefined) {
    assertSupported3DImageInput(input.image_url, "input.image_url");
  }
  if (input.image_urls !== undefined) {
    if (!Array.isArray(input.image_urls) || input.image_urls.length === 0) {
      throw new Error("input.image_urls must be a non-empty array");
    }
    if (input.image_urls.length > MAX_THREE_D_IMAGE_URLS) {
      throw new Error("input.image_urls supports at most " + MAX_THREE_D_IMAGE_URLS + " images");
    }
    for (let i = 0; i < input.image_urls.length; i++) {
      assertSupported3DImageInput(input.image_urls[i], "input.image_urls[" + i + "]");
    }
  }

  const hasPrompt = typeof input.prompt === "string" && input.prompt.trim().length > 0;
  const hasImage = Boolean(input.image_url) || (Array.isArray(input.image_urls) && input.image_urls.length > 0);
  if (!hasPrompt && !hasImage) {
    throw new Error("3D generation requires input.prompt, input.image_url, or input.image_urls");
  }

  return input;
}

export function buildSubmitRequest(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  const input = normalize3DInput(req);
  const body = {
    model: trimmed(ctx.upstreamModel || ctx.model),
    input: input,
  };
  const params = plainObject(req.parameters);
  if (params && Object.keys(params).length > 0) {
    body.parameters = params;
  }
  const headers = {
    "Content-Type": "application/json",
    "X-DashScope-Async": "enable",
  };
  if (trimmed(ctx.apiKey)) {
    headers.Authorization = "Bearer " + trimmed(ctx.apiKey);
  }
  const hasImage = Boolean(input.image_url) || (Array.isArray(input.image_urls) && input.image_urls.length > 0);
  return {
    url: dashscopeApiV1Base(ctx.baseUrl) + "/services/aigc/video-generation/3d-generation",
    method: "POST",
    headers: headers,
    body: body,
    action: hasImage ? "image_to_3d" : "text_to_3d",
  };
}

export function parseSubmitResponse(_ctx, resp) {
  const body = plainObject(resp && resp.body) || {};
  const output = plainObject(body.output) || {};
  const taskId = trimmed(output.task_id || body.task_id);
  if (!taskId) {
    throw new Error(trimmed(body.message || output.message || body.code) || "DashScope 3D response missing task_id");
  }
  return {
    taskId: taskId,
    taskData: body,
  };
}

export function buildQueryRequest(ctx) {
  const headers = {};
  if (trimmed(ctx.apiKey)) headers.Authorization = "Bearer " + trimmed(ctx.apiKey);
  return {
    url: dashscopeApiV1Base(ctx.baseUrl) + "/tasks/" + encodeURIComponent(trimmed(ctx.taskId)),
    method: "GET",
    headers: headers,
  };
}

function extract3DModelUrl(output) {
  if (!output) return "";
  if (trimmed(output.model_url)) return trimmed(output.model_url);
  const modelUrls = plainObject(output.model_urls);
  if (modelUrls) {
    for (const key of ["glb", "pbr_model", "model", "obj", "fbx", "usdz", "stl"]) {
      if (trimmed(modelUrls[key])) return trimmed(modelUrls[key]);
    }
    for (const key of Object.keys(modelUrls)) {
      if (trimmed(modelUrls[key])) return trimmed(modelUrls[key]);
    }
  }
  for (const entry of Array.isArray(output.results) ? output.results : []) {
    const result = plainObject(entry);
    if (!result) continue;
    const url = trimmed(result.pbr_model_url) || trimmed(result.model_url) || trimmed(result.url);
    if (url) return url;
  }
  return "";
}

export function parseTaskResult(_ctx, body) {
  const obj = plainObject(body) || {};
  const output = plainObject(obj.output) || {};
  const status = trimmed(output.task_status || obj.task_status).toUpperCase();
  if (status === "PENDING" || status === "QUEUED") return { status: "QUEUED" };
  if (status === "RUNNING" || status === "PROCESSING") return { status: "IN_PROGRESS" };
  if (status === "SUCCEEDED" || status === "COMPLETED" || status === "SUCCESS") {
    const modelUrl = extract3DModelUrl(output);
    if (!modelUrl) return { status: "FAILURE", reason: "3D generation succeeded without a downloadable model" };
    return { status: "SUCCESS", progress: "100%", url: modelUrl };
  }
  if (status === "FAILED" || status === "CANCELLED" || status === "CANCELED" || status === "ERROR") {
    return {
      status: "FAILURE",
      reason: trimmed(output.message || obj.message || output.code || obj.code) || "3D generation task failed",
    };
  }
  return { status: "UNKNOWN", reason: "unrecognized status: " + status };
}

export function extractUsage(_ctx) {
  return { count: 1 };
}

export function extractUsageOnComplete(_task, _taskResult, body) {
  const obj = plainObject(body) || {};
  const usage = plainObject(obj.usage) || {};
  const rawCount = Number(usage.count);
  if (Number.isInteger(rawCount) && rawCount > 0 && rawCount <= MAX_THREE_D_COUNT) {
    return { count: rawCount };
  }
  return { count: 1 };
}

export const native = {
  create3DTask: function (ctx) {
    if (!ctx.body || ctx.body.kind !== "json") {
      throw new Error("JSON body required");
    }
    const req = plainObject(ctx.body.value);
    if (!req) throw new Error("request body must be an object");
    const model = trimmed(req.model);
    if (!model) throw new Error("model is required");
    const input = normalize3DInput(req);
    const requestBody = Object.assign({}, req, { model: model, input: input });
    const hasImage = Boolean(input.image_url) || (Array.isArray(input.image_urls) && input.image_urls.length > 0);
    return {
      kind: "submit",
      model: model,
      action: hasImage ? "image_to_3d" : "text_to_3d",
      requestBody: requestBody,
    };
  },
  taskCreated: function (_ctx, task) {
    return {
      id: task.task_id,
      task_id: task.task_id,
      object: "3d.generation.job",
      status: "queued",
      created_at: Number(task.created_at || 0),
    };
  },
  taskStatus: function (_ctx, task) {
    const statuses = {
      NOT_START: "queued",
      SUBMITTED: "queued",
      QUEUED: "queued",
      IN_PROGRESS: "processing",
      SUCCESS: "succeeded",
      FAILURE: "failed",
    };
    const data = plainObject(task.data) || {};
    const output = plainObject(data.output) || {};
    const out = {
      id: task.task_id,
      task_id: task.task_id,
      object: "3d.generation.job",
      status: statuses[task.status] || "unknown",
      progress: task.progress || "0%",
      created_at: Number(task.created_at || 0),
    };
    if (Number(task.finished_at || 0) > 0) out.finished_at = Number(task.finished_at);
    const modelUrl = extract3DModelUrl(output);
    if (modelUrl) out.model_url = modelUrl;
    if (plainObject(output.model_urls)) out.model_urls = output.model_urls;
    if (Array.isArray(output.render_urls)) out.render_urls = output.render_urls;
    if (task.status === "FAILURE") {
      out.error = { message: task.fail_reason || "3D generation task failed" };
    }
    return out;
  },
};
