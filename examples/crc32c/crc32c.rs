// CRC-32C (Castagnoli), reflected polynomial. The Python wrapper passes UTF-8 bytes.
#[no_mangle]
pub unsafe extern "C" fn crc32c(data: *const u8, len: usize) -> u32 {
    if len == 0 {
        return 0;
    }
    let mut crc = u32::MAX;
    for &byte in std::slice::from_raw_parts(data, len) {
        crc ^= u32::from(byte);
        for _ in 0..8 {
            crc = (crc >> 1) ^ (0x82f63b78 & 0u32.wrapping_sub(crc & 1));
        }
    }
    !crc
}
