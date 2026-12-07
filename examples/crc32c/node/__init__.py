import ctypes
from pathlib import Path


_crc = ctypes.CDLL(str(Path(__file__).with_name("_crc32c.so"))).crc32c
_crc.argtypes = (ctypes.c_char_p, ctypes.c_size_t)
_crc.restype = ctypes.c_uint32


class RegistryCRC32C:
    @classmethod
    def INPUT_TYPES(cls):
        return {"required": {"text": ("STRING",)}}

    RETURN_TYPES = ("STRING",)
    FUNCTION = "checksum"
    CATEGORY = "examples"

    def checksum(self, text):
        data = text.encode("utf-8")
        return (f"{_crc(data, len(data)):08x}",)


NODE_CLASS_MAPPINGS = {"RegistryCRC32C": RegistryCRC32C}
