import type { GetApiV1SessionsByIdMessagesByOrdinalImagesByIndexPathParameters as ImageCoordinates } from "../api/generated/models/getApiV1SessionsByIdMessagesByOrdinalImagesByIndexPathParameters.js";
import { ApiError, getGeneratedBase } from "../api/runtime.js";
import { m } from "../i18n/index.js";

export const sourceImageDeviceKey = Symbol("source image device");

export type ImageMessage = { sessionId: string; ordinal: number; content: string; device?: string };

// Rebuild the request with the generated client. Transcript HTML never chooses
// the destination origin or another message for an authenticated request.
export function sessionImageCoordinates(
  href: string,
  message: ImageMessage,
): ImageCoordinates | null {
  if (!href.startsWith("/") || href.startsWith("//") || !href.includes("/images/")) return null;
  const base = getGeneratedBase();
  const prefix = base ? new URL(base, document.baseURI).pathname.replace(/\/$/, "") : "";
  const path = prefix && href.startsWith(prefix + "/") ? href.slice(prefix.length) : href;
  const match = /^\/api\/v1\/sessions\/([^/?#\\]+)\/messages\/(\d+)\/images\/(\d+)$/.exec(path);
  if (!match) return null;
  const ordinal = Number(match[2]);
  const index = Number(match[3]);
  if (ordinal !== message.ordinal || !Number.isSafeInteger(index)) return null;
  try {
    const id = decodeURIComponent(match[1]!);
    if (id !== message.sessionId || id === "." || id === "..") return null;
    return { id, ordinal, index };
  } catch {
    return null;
  }
}

export function sessionImageLabel(name: string, device?: string): string {
  return device
    ? m.message_content_load_device_image({ name, device })
    : m.message_content_load_image({ name });
}

export function imageFailure(error: unknown, name: string): string {
  if (error instanceof ApiError) {
    switch (error.code) {
      case "device_offline":
        return m.message_content_image_offline({ name });
      case "device_not_enrolled":
        return m.message_content_image_not_enrolled({ name });
      case "image_not_found":
        return m.message_content_image_not_found({ name });
      case "image_not_allowed":
        return m.message_content_image_not_allowed({ name });
      case "collection_paused":
        return m.message_content_image_collection_paused({ name });
      case "image_source_ambiguous":
        return m.message_content_image_ambiguous({ name });
      case "device_busy":
        return m.message_content_image_busy({ name });
      case "device_timeout":
        return m.message_content_image_timeout({ name });
    }
  }
  return m.message_content_image_unavailable({ name });
}
