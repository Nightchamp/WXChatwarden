use std::io::{BufRead, Cursor, Seek};

use image::codecs::{gif::GifDecoder, jpeg::JpegEncoder, webp::WebPDecoder};
use image::imageops::FilterType;
use image::{AnimationDecoder, DynamicImage, ImageDecoder, Limits, RgbImage};
use pyo3::prelude::*;
use pyo3::types::PyBytes;

const MAX_INPUT: usize = 8 * 1024 * 1024;
const MAX_DIMENSION: u32 = 1024;
const MAX_FRAMES: usize = 128;
const MAX_DECODED: usize = 32 * 1024 * 1024;
const FRAME_SAMPLES: usize = 4;
const CELL: u32 = 300;
const MARGIN: u32 = 4;

fn from_decoder<'a, D>(mut decoder: D) -> Option<(Vec<u8>, usize, usize)>
where
    D: ImageDecoder + AnimationDecoder<'a>,
{
    let (width, height) = decoder.dimensions();
    if width == 0 || height == 0 || width > MAX_DIMENSION || height > MAX_DIMENSION {
        return None;
    }
    let frame_bytes = (width as usize) * (height as usize) * 4;
    let mut limits = Limits::default();
    limits.max_image_width = Some(MAX_DIMENSION);
    limits.max_image_height = Some(MAX_DIMENSION);
    limits.max_alloc = Some(MAX_DECODED as u64);
    decoder.set_limits(limits).ok()?;

    let mut frames = Vec::new();
    for frame in decoder.into_frames() {
        if frames.len() == MAX_FRAMES || (frames.len() + 1) * frame_bytes > MAX_DECODED {
            return None;
        }
        frames.push(frame.ok()?.into_buffer());
    }
    let count = frames.len();
    if count <= 1 {
        return None;
    }
    let samples = count.min(FRAME_SAMPLES);
    let sheet_width = samples as u32 * (CELL + MARGIN) + MARGIN;
    let mut sheet = RgbImage::new(sheet_width, CELL + 2 * MARGIN);
    for index in 0..samples {
        let frame_index =
            (index as f64 * (count - 1) as f64 / (samples - 1) as f64).round_ties_even() as usize;
        let frame = std::mem::take(&mut frames[frame_index]);
        let thumb = DynamicImage::ImageRgba8(frame)
            .resize(CELL, CELL, FilterType::Triangle)
            .into_rgba8();
        let left = MARGIN + index as u32 * (CELL + MARGIN) + (CELL - thumb.width()) / 2;
        let top = MARGIN + (CELL - thumb.height()) / 2;
        for (x, y, pixel) in thumb.enumerate_pixels() {
            let [r, g, b, a] = pixel.0;
            let over_black = |v: u8| ((u16::from(v) * u16::from(a) + 127) / 255) as u8;
            sheet.put_pixel(
                left + x,
                top + y,
                image::Rgb([over_black(r), over_black(g), over_black(b)]),
            );
        }
    }
    let mut jpeg = Vec::new();
    JpegEncoder::new_with_quality(&mut jpeg, 90)
        .encode_image(&sheet)
        .ok()?;
    Some((jpeg, count, samples))
}

fn webp<'a, R: BufRead + Seek + 'a>(input: R) -> Option<(Vec<u8>, usize, usize)> {
    let decoder = WebPDecoder::new(input).ok()?;
    if !decoder.has_animation() {
        return None;
    }
    from_decoder(decoder)
}

fn animation(input: &[u8]) -> Option<(Vec<u8>, usize, usize)> {
    if input.len() > MAX_INPUT {
        return None;
    }
    if input.starts_with(b"GIF87a") || input.starts_with(b"GIF89a") {
        return from_decoder(GifDecoder::new(Cursor::new(input)).ok()?);
    }
    if input.starts_with(b"RIFF") && input.get(8..12) == Some(b"WEBP") {
        return webp(Cursor::new(input));
    }
    None
}

#[pyfunction]
pub fn animation_sheet(py: Python<'_>, input: &[u8]) -> Option<(Py<PyBytes>, usize, usize)> {
    let (jpeg, count, samples) = py.detach(|| animation(input))?;
    Some((PyBytes::new(py, &jpeg).unbind(), count, samples))
}
