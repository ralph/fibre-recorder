#!/bin/sh
# Prints the Homebrew formula for a release. It's a formula and not a cask, as
# only a formula can have a service (`brew services`).
# Usage: packaging/homebrew/formula.sh OWNER/REPOSITORY VERSION SHA256
set -eu
cat <<RUBY
class FibreRecorder < Formula
  desc "IPTV recorder for Fibre Tuner and other apps"
  homepage "https://github.com/$1"
  url "https://github.com/$1/releases/download/v$2/fibre-recorder_$2_macos.tar.gz"
  sha256 "$3"

  depends_on "ffmpeg"
  depends_on :macos

  def install
    bin.install "fibre-recorder"
  end

  def caveats
    <<~EOS
      To start Fibre Recorder now and at every login:
        brew services start fibre-recorder
      Then get a code for Fibre Tuner:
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
