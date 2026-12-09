import os
import stat

from statefs_client.credentials import IdentityFile


def test_rewrite_tightens_a_world_readable_identity_file(tmp_path):
    """OPS-5 / SR-38: rewriting an identity file that already exists with
    loose permissions leaves it owner-only. os.open's mode applies only at
    creation, so before the fix a 0o644 file stayed 0o644."""
    path = tmp_path / "identity.json"
    path.write_text("{}")
    os.chmod(path, 0o644)

    IdentityFile.generate("alice").write(str(path))

    mode = stat.S_IMODE(os.stat(path).st_mode)
    assert mode == 0o600, f"identity file mode is {oct(mode)} after a rewrite, want 0o600"
