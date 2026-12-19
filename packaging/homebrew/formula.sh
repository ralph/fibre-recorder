#!/bin/sh
# Prints the Homebrew formula for a release. It's a formula and not a cask, as
# only a formula can have a service (`brew services`).
# Usage: packaging/homebrew/formula.sh OWNER/REPOSITORY VERSION CHECKSUMS
# CHECKSUMS is the release's checksums.txt.
set -eu
archive=fibre-recorder_$2_macos.tar.gz
sha=$(awk -v f="$archive" '$2 == f { print $1 }' "$3")
[ -n "$sha" ] || { echo "$3: there's no $archive" >&2; exit 1; }
cat <<RUBY
class FibreRecorder < Formula
  desc "IPTV recorder for Fibre Tuner and other apps"
  homepage "https://github.com/$1"
  license "Apache-2.0"
  url "https://github.com/$1/releases/download/v$2/$archive"
  sha256 "$sha"

  depends_on "ffmpeg"
  depends_on :macos

  def install
    bin.install "fibre-recorder"
  end

  def caveats
    <<~EOS
      Once Fibre Recorder is running, get a code for Fibre Tuner:
        fibre-recorder pair
      Recordings are saved in ~/Movies/Fibre Recorder.
    EOS
  end

  service do
    run [opt_bin/"fibre-recorder", "serve"]
    keep_alive true
    environment_variables PATH: std_service_path_env
    log_path var/"log/fibre-recorder.log"
    error_log_path var/"log/fibre-recorder.log"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/fibre-recorder version")
  end
end
RUBY
