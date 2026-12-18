import { useState } from 'react';
import type { Video } from '../api/client';

/** thumb: a list row; cover: an item page. */
export type ArtSize = 'thumb' | 'cover';

/*
 * Artwork goes to the browser as same-origin bytes: an img sends no header,
 * so the server takes the media pages' cookie for a same-origin GET. No
 * token is ever in the URL.
 */
const videoSize: Record<ArtSize, Video['ArtworkSize']> = { thumb: 'small', cover: 'medium' };
const audioSize: Record<ArtSize, number> = { thumb: 96, cover: 600 };

/** The video API's picture for an item: poster first, else its still. */
export function videoArt(a: Video['ItemArtwork'], size: ArtSize): string | undefined {
  const ref = a.poster ?? a.thumb;
  return ref && `/api/v1/artwork/${encodeURIComponent(ref.id)}/${videoSize[size]}`;
}

export function audioArt(hash: string | null | undefined, size: ArtSize): string | undefined {
  return hash ? `/v1/artwork/${encodeURIComponent(hash)}?size=${audioSize[size]}` : undefined;
}

/**
 * An item's picture, or a plain placeholder when it has none or it cannot
 * be loaded. In lists the title sits beside it, so there alt is empty.
 */
export function Artwork({ src, size, alt = '' }: { src: string | undefined; size: ArtSize; alt?: string }) {
  const [failed, setFailed] = useState<string>();
  if (!src || failed === src) return <span className={`art art-${size} art-none`} aria-hidden="true" />;
  return <img className={`art art-${size}`} src={src} alt={alt} loading="lazy" decoding="async" onError={() => setFailed(src)} />;
}
