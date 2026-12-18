import { describe, expect, it } from 'vitest';

import {
  capIsSingleUpload,
  exactBytesHint,
  formatSize,
  GIB,
  limitOfDetail,
  MAX_SINGLE_UPLOAD,
  MAX_UPLOAD_LIMIT,
  MIB,
  NOT_A_SIZE,
  NOT_ACCEPTED_REASON,
  notASize,
  parseSize,
  SINGLE_UPLOAD_REASON,
  SIZE_RULE,
  sizeFieldOf,
  TIB,
  tooLargeReason,
  tooLargeReasonOf,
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

  it.each<[number | undefined, boolean]>([
    [undefined, true],
    [0, true],
    [8 * MIB, false],
    [MAX_SINGLE_UPLOAD, false],
    [MAX_SINGLE_UPLOAD + 1, true],
    [MAX_UPLOAD_LIMIT, true],
  ])('takes a limit of %s to be capped by one console upload: %s', (limit, capped) => {
    expect(capIsSingleUpload(limit)).toBe(capped);
  });

  it.each<[string, string | undefined, string | undefined, number, number | undefined, string]>([
    ['the limit it names', 'EntityTooLarge', 'the upload limit is 8388608 bytes', 9 * MIB, undefined, tooLargeReason(8 * MIB)],
    ['the limit it names over the session', 'EntityTooLarge', 'the upload limit is 8388608 bytes', 9 * MIB, 32 * MIB, tooLargeReason(8 * MIB)],
    ['5 GiB named, no own limit below it', 'EntityTooLarge', 'the upload limit is 5368709120 bytes', 6 * GIB, TIB, SINGLE_UPLOAD_REASON],
    ['5 GiB named as the own limit', 'EntityTooLarge', 'the upload limit is 5368709120 bytes', 6 * GIB, MAX_SINGLE_UPLOAD, tooLargeReason(MAX_SINGLE_UPLOAD)],
    ['no figure, a file over 5 GiB', 'EntityTooLarge', undefined, 6 * GIB, undefined, SINGLE_UPLOAD_REASON],
    ['no figure, the session limit below 5 GiB', 'EntityTooLarge', undefined, 9 * MIB, 8 * MIB, tooLargeReason(8 * MIB)],
    ['no figure, no limit known', 'EntityTooLarge', undefined, 9 * MIB, undefined, tooLargeReason(undefined)],
    ['not the API own 413', undefined, undefined, 9 * MIB, 8 * MIB, NOT_ACCEPTED_REASON],
    ['another code', 'UnexpectedResponse', 'the upload limit is 8388608 bytes', 9 * MIB, 8 * MIB, NOT_ACCEPTED_REASON],
  ])('says a 413 of %s', (_what, code, detail, size, limit, reason) => {
    expect(tooLargeReasonOf({ code, detail, size, limit })).toBe(reason);
  });

  it('hints the exact bytes typed, and a stored size shown rounded as what is kept', () => {
    expect(exactBytesHint({ text: '', unit: 'GiB' })).toBe('');
    expect(exactBytesHint({ text: '1.5', unit: 'MiB' })).toBe('= 1,572,864 bytes');
    expect(exactBytesHint({ text: 'lots', unit: 'MiB' })).toBe(NOT_A_SIZE);
    // 1 GiB + 1 byte is shown as 1 GiB: the hint says the bytes kept, not 1,073,741,824.
    const odd = GIB + 1;
    const initial = { text: '1', unit: 'GiB' as const };
    expect(exactBytesHint(initial, { initial, bytes: odd })).toBe('= 1,073,741,825 bytes (the amount is shown rounded)');
    // Changed, it is what is typed again.
    expect(exactBytesHint({ text: '2', unit: 'GiB' }, { initial, bytes: odd })).toBe('= 2,147,483,648 bytes');
    // 500 bytes is shown as 0 MiB, which is not a size: the bytes kept are said.
    const small = { text: '0', unit: 'MiB' as const };
    expect(exactBytesHint(small, { initial: small, bytes: 500 })).toBe('= 500 bytes (the amount is shown rounded)');
    // Shown exactly: no mark.
    const exact = { text: '8', unit: 'MiB' as const };
    expect(exactBytesHint(exact, { initial: exact, bytes: 8 * MIB })).toBe('= 8,388,608 bytes');
  });

  it('tells a field that is not a size from an empty one', () => {
    expect(notASize({ text: '', unit: 'GiB' })).toBe(false);
    expect(notASize({ text: '2', unit: 'GiB' })).toBe(false);
    expect(notASize({ text: '0', unit: 'GiB' })).toBe(true);
    expect(notASize({ text: '1,5', unit: 'GiB' })).toBe(true);
  });
});
