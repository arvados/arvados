// Copyright (C) The Arvados Authors. All rights reserved.
//
// SPDX-License-Identifier: AGPL-3.0

// General note about using a string as binary byte array (for compatibility):
// We actually want lone surrogates. The String length property, slice method,
// split method, and indexing all work on the UTF-16 basis (may produce lone
// surrogates), but iterating produces Unicode characters that can be wider
// than 16 bits. (So String#split() is okay, while Array.from() isn't.)

// "mpint" stands for multi-precision integer, encoded as a 32-bit size
// followed by "size" bytes of data.
const MPINT_SIZE_BYTES = 4;
const ERROR_MESSAGE = 'Public key is invalid';

export const isSshPublicKey = (value: string): string | undefined => {
    // An OpenSSH public key is KEY-TYPE SPACE KEY-DATA [SPACE COMMENT],
    // where the optional comment is free text. We simply ignore the comment.
    const [keyType, keyString] = value.split(" ", 3);
    if (keyString === undefined) return ERROR_MESSAGE;

    let keyData: string | undefined;
    try {
        keyData = window.atob(keyString);
    } catch (e) {
        return ERROR_MESSAGE;
    }

    switch (keyType) {
        case "ssh-rsa":
            return isRsaKeyData(keyData) ? undefined : ERROR_MESSAGE;
        case "ssh-ed25519":
            return isEd25519KeyData(keyData) ? undefined : ERROR_MESSAGE;
        default:
            return "Unknown key type (currently supported: RSA, Ed25519)";
    }
};

// See RFC 4253; https://www.rfc-editor.org/info/rfc4253/#section-6.6
const isRsaKeyData = (inputData: string): boolean => {
    return validateSegments(inputData, [
        // First segment always encodes the ASCII string "ssh-rsa".
        (segment: string) => segment === "ssh-rsa",
        // Exponent e; at least 1 byte, in practice almost always 0x010001.
        (segment: string) => isGoodRsaMpInt(segment, 1),
        // Modulus n; min size is 1024 bits (128 bytes); see ssh-keygen(1).
        (segment: string) => isGoodRsaMpInt(segment, 128),
    ]);
};


// See RFC 8709; https://www.rfc-editor.org/info/rfc8709/#section-4
const isEd25519KeyData = (inputData: string): boolean => {
    return validateSegments(inputData, [
        // First segment always encodes the ASCII string "ssh-ed25519".
        (segment: string) => segment === "ssh-ed25519",
        // Fixed-size 32-bit key.
        (segment: string) => segment.length === 32,
    ]);
};

const getMpIntSegment = (stream: string): string | null => {
    if (stream.length < MPINT_SIZE_BYTES) return null;

    const size = arrayToUint(
        stream.slice(0, MPINT_SIZE_BYTES).split("").map((c) => c.charCodeAt(0))
    );
    const end = size + MPINT_SIZE_BYTES;
    if (stream.length < end) return null;  // size is out of bound.

    return stream.slice(MPINT_SIZE_BYTES, end);
};

// Interpret uint8 array as little-endian unsigned integer.
// In practice, only use it for small-size arrays.
const arrayToUint = (intArray: readonly number[]): number => {
    const maxIdx = intArray.length - 1;
    if (maxIdx < 0) return 0;
    return intArray.reduce(
        (sum, curr, idx) => sum + curr * (1 << (8 * (maxIdx - idx))),
        0  // init
    );
};

const isGoodRsaMpInt = (segment: string, minSize: number): boolean => (
    segment.length >= minSize
    // When interpreted as a signed integer, sign (formally most significant)
    // bit must be zero. This is why a modulus may have 1-byte zero padding.
    && !(segment.charCodeAt(0) & 0x0080)  // leading bit in UTF-16 encoding
);

type SegmentValidator = (string) => boolean;

const validateSegments = (inputData: string, validators: readonly SegmentValidator[]): boolean => {
    let pos = 0;
    for (const validator of validators) {
        const segment = getMpIntSegment(inputData.slice(pos));
        if (segment === null || !validator(segment)) return false;
        pos += segment.length + MPINT_SIZE_BYTES;
    }
    if (pos !== inputData.length) return false;  // there's trailing data.
    return true;
};
