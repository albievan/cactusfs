import { describe, expect, it } from 'vitest';

import {
  formatSize,
  GIB,
  limitOfDetail,
  MAX_SINGLE_UPLOAD,
  MAX_UPLOAD_LIMIT,
  MIB,
  parseSize,
  SIZE_RULE,
  sizeFieldOf,
  TIB,
  tooLargeReason,
  uploadCeiling,
  type SizeUnit,
} from './size';

describe('sizes of uploads', () => {
  it('knows S3 maxima in bytes', () => {
    expect(MAX_UPLOAD_LIMIT).toBe(5_497_558_138_880);
    expect(MAX_SINGLE_UPLOAD).toBe(5_368_709_120);
  });

  it.each<[string, SizeUnit, number]>([
    ['1', 'MiB', MIB],
    ['8', 'MiB', 8 * MIB],
    ['1.5', 'MiB', 1_572_864],
    ['0.5', 'GiB', 512 * MIB],
    ['5', 'GiB', 5 * GIB],
    ['5', 'TiB', MAX_UPLOAD_LIMIT],
    ['1.25', 'TiB', 1.25 * TIB],
    [' 2 ', 'GiB', 2 * GIB],
    ['007', 'MiB', 7 * MIB],
    // Not a whole byte: rounded down. 0.001 MiB is 1048.576 bytes.
    ['0.001', 'MiB', 1048],
    ['1.333', 'GiB', 1_431_297_851],
    ['4.999', 'TiB', 5_496_458_627_252],
  ])('reads %s %s as %d bytes', (text, unit, bytes) => {
    expect(parseSize(text, unit)).toBe(bytes);
  });

  it.each<[string, SizeUnit]>([
    ['', 'MiB'],
    ['0', 'MiB'],
    ['0.000', 'GiB'],
    ['-1', 'GiB'],
    ['1,5', 'GiB'],
    ['1.2345', 'GiB'],
    ['.5', 'GiB'],
    ['5.', 'GiB'],
    ['1e3', 'MiB'],
    ['5.001', 'TiB'],
    ['6', 'TiB'],
    ['5121', 'GiB'],
    ['big', 'GiB'],
    ['99999999999999', 'MiB'],
  ])('refuses %j %s with the rule', (text, unit) => {
    expect(() => parseSize(text, unit)).toThrow(SIZE_RULE);
  });

  it.each<[number, string, SizeUnit, boolean]>([
    [MIB, '1', 'MiB', true],
    [1_572_864, '1.5', 'MiB', true],
    [5 * GIB, '5', 'GiB', true],
    [512 * MIB, '512', 'MiB', true],
    [MAX_UPLOAD_LIMIT, '5', 'TiB', true],
    [1.25 * TIB, '1.25', 'TiB', true],
    // 1 GiB + 1 byte is no amount of three decimals of any unit.
    [GIB + 1, '1', 'GiB', false],
    // Below a MiB: in MiB, rounded.
    [1, '0', 'MiB', false],
    [1048, '0.001', 'MiB', true],
  ])('begins a field for %d bytes as %s %s (exact: %s)', (bytes, text, unit, exact) => {
    expect(sizeFieldOf(bytes)).toEqual({ text, unit, exact });
  });

  it('reads back as the same bytes every field it calls exact, and never more bytes than it began with', () => {
    // A property over sizes from 1 byte to 5 TiB: round figures, figures a
    // byte off them, and a spread of others, drawn from a fixed seed.
    let seed = 46;
    const next = () => {
      seed = (seed * 1_103_515_245 + 12_345) % 2_147_483_648;
      return seed / 2_147_483_648;
    };
    const sizes: number[] = [1, 2, 1023, 1024, MIB - 1, MIB, MIB + 1, GIB - 1, GIB, MAX_SINGLE_UPLOAD, MAX_UPLOAD_LIMIT];
    for (let i = 0; i < 500; i += 1) {
      sizes.push(Math.max(1, Math.floor(next() * MAX_UPLOAD_LIMIT)));
      sizes.push(Math.max(1, Math.floor(next() * 4096) * MIB));
    }
    for (const bytes of sizes) {
      const field = sizeFieldOf(bytes);
      expect(field.text).toMatch(/^\d+(\.\d{1,3})?$/);
      if (field.exact) {
        expect(parseSize(field.text, field.unit)).toBe(bytes);
      }
      if (bytes % MIB === 0) {
        expect(field.exact).toBe(true);
      }
    }
  });

  it.each([
    [1, '1 byte'],
    [512, '512 bytes'],
    [1536, '1.5 KiB'],
    [MIB, '1 MiB'],
    [8 * MIB, '8 MiB'],
    [1_572_864, '1.5 MiB'],
    [5 * GIB, '5 GiB'],
    [1.25 * TIB, '1.25 TiB'],
    [MAX_UPLOAD_LIMIT, '5 TiB'],
    [GIB + 1, '1 GiB'],
  ])('shows %d bytes as %s', (bytes, text) => {
    expect(formatSize(bytes)).toBe(text);
  });

  it.each<[number | undefined, number]>([
    [undefined, MAX_SINGLE_UPLOAD],
    [0, MAX_SINGLE_UPLOAD],
    [8 * MIB, 8 * MIB],
    [MAX_SINGLE_UPLOAD, MAX_SINGLE_UPLOAD],
    [MAX_UPLOAD_LIMIT, MAX_SINGLE_UPLOAD],
  ])('expects at most min(limit, 5 GiB) in one upload: %s gives %d', (limit, ceiling) => {
    expect(uploadCeiling(limit)).toBe(ceiling);
  });

  it.each<[string | undefined, number | undefined]>([
    ['8388608', 8 * MIB],
    ['The upload limit is 8388608 bytes.', 8 * MIB],
    // As the admin API words it (adminapi/handler.go, PLAN AM.6).
    ['the upload limit is 8388608 bytes', 8 * MIB],
    // Two figures, or none: which one is the limit is not guessed.
    ['The object is 9437184 bytes; the limit is 8388608 bytes.', undefined],
    ['Request body too large', undefined],
    ['', undefined],
    [undefined, undefined],
  ])('reads the limit a 413 names in %j as %s', (detail, limit) => {
    expect(limitOfDetail(detail)).toBe(limit);
  });

  it('says a file is over the limit, with the limit when it is known', () => {
    expect(tooLargeReason(8 * MIB)).toBe('Not stored: the file is larger than your upload limit of 8 MiB.');
    expect(tooLargeReason(undefined)).toBe('Not stored: the file is larger than your upload limit.');
  });
});
