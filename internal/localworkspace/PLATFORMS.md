# Supported platforms

- Linux is the supported platform for the full workspace surface and is covered by the package tests.
- On Linux, secure file creation uses parent directory descriptors with no-follow opens, and git snapshot copies read only through pinned directory descriptors.
- On macOS and the other BSD and Solaris platforms with verified file identity and link counts, reading, listing, and searching through the confined workspace root remain available.
- On macOS and the other BSD and Solaris platforms, file modification and git status and diff operations return an unsupported platform error because the secure descriptor based mechanisms they require are not available through the standard library on those platforms.
- On every other platform, file identity and hard link detection cannot be verified, so regular file reads are refused as unsupported and no file content is returned.
- On every other platform, listing and confinement checks remain available because they use only portable metadata through the confined workspace root and never open file content.
- On every non-Linux platform, file modification and git status and diff operations return an unsupported platform error.
- macOS and other non-Linux platform behavior is exercised on Linux through the portable root backend and the unverifiable stat fallback.
- The portable fallback tests do not run macOS, Windows, or any other non-Linux operating system, and support for those systems is not claimed beyond the fail-closed behavior described above.
