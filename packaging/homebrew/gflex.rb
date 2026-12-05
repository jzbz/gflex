class Gflex < Formula
  desc "Program Werewolf VFLEX USB-C PD adapters over USB-MIDI"
  homepage "https://github.com/jzbz/gflex"
  version "__VERSION__"
  license "MIT"

  livecheck do
    url :stable
    strategy :github_latest
  end

  depends_on :linux

  on_arm do
    url "https://github.com/jzbz/gflex/releases/download/v__VERSION__/gflex-v__VERSION__-linux-arm64", using: :nounzip
    sha256 "__SHA256_ARM64__"
  end

  on_intel do
    url "https://github.com/jzbz/gflex/releases/download/v__VERSION__/gflex-v__VERSION__-linux-amd64", using: :nounzip
    sha256 "__SHA256_AMD64__"
  end

  def install
    arch = Hardware::CPU.arm? ? "arm64" : "amd64"
    bin.install "gflex-v#{version}-linux-#{arch}" => "gflex"
    generate_completions_from_executable(bin/"gflex", "completion")
  end

  def caveats
    <<~EOS
      The USB transport (--transport usb) and firmware operations require a udev rule:
        sudo #{opt_bin}/gflex install-udev
    EOS
  end

  test do
    assert_match "v#{version}", shell_output("#{bin}/gflex version")
    assert_match "04 92 2e e0", shell_output("#{bin}/gflex voltage set 12V --dry-run")
  end
end
