{ inputs }:
{ pkgs, ... }:
{
  # List packages installed in system profile. To search by name, run:
  # $ nix-env -qaP | grep wget

  ids.gids.nixbld = 350;
  nix = {
    package = pkgs.nix;
    settings = {
      "extra-experimental-features" = [
        "nix-command"
        "flakes"
      ];
      # Hard-link identical files in the store to save space.
      auto-optimise-store = true;
    };

    # Garbage collect old generations on a schedule.
    gc = {
      automatic = true;
      interval = {
        Weekday = 7;
        Hour = 8;
        Minute = 15;
      };
      options = "--delete-older-than 14d";
    };
  };

  system.primaryUser = "konstantin";
  system.activationScripts.postActivation.text = ''
    printf >&2 'setting up dictionaries...\n'
    sudo --user konstantin mkdir -p /Users/konstantin/Library/Dictionaries
    sudo --user konstantin ${pkgs.rsync}/bin/rsync \
      --archive \
      --copy-links \
      --delete-during \
      --delete-missing-args \
      ${inputs.webster-dictionary}/* \
      /Users/konstantin/Library/Dictionaries/"Webster's Unabridged Dictionary (1913).dictionary"
  '';

  # Necessary for using flakes on this system.
  nix.settings.experimental-features = "nix-command flakes";

  nix.settings.trusted-users = [
    "root"
    "konstantin"
  ];

  # Create /etc/zshrc that loads the nix-darwin environment.
  programs.zsh.enable = true; # default shell on catalina
  # home-manager runs compinit and starship sets the prompt; skip the
  # duplicate compinit/promptinit in /etc/zshrc.
  programs.zsh.enableCompletion = false;
  programs.zsh.promptInit = "";
  # programs.fish.enable = true;

  environment.interactiveShellInit = ''
    ulimit -Sn 65536
    if [ -n "$REX_BIN_DIR" ]; then
      export PATH="$REX_BIN_DIR:$PATH"
    fi
  '';

  # Set Git commit hash for darwin-version.
  system.configurationRevision = inputs.self.rev or inputs.self.dirtyRev or null;

  # Used for backwards compatibility, please read the changelog before changing.
  # $ darwin-rebuild changelog
  system.stateVersion = 4;

  system.defaults.NSGlobalDomain.AppleKeyboardUIMode = 3;
  system.defaults.NSGlobalDomain.ApplePressAndHoldEnabled = false;
  system.defaults.NSGlobalDomain.InitialKeyRepeat = 15;
  system.defaults.NSGlobalDomain.KeyRepeat = 2;
  system.defaults.NSGlobalDomain.NSAutomaticCapitalizationEnabled = false;
  system.defaults.NSGlobalDomain.NSAutomaticDashSubstitutionEnabled = false;
  system.defaults.NSGlobalDomain.NSAutomaticPeriodSubstitutionEnabled = false;
  system.defaults.NSGlobalDomain.NSAutomaticQuoteSubstitutionEnabled = false;
  system.defaults.NSGlobalDomain.NSAutomaticSpellingCorrectionEnabled = false;
  system.defaults.NSGlobalDomain.NSNavPanelExpandedStateForSaveMode = true;
  system.defaults.NSGlobalDomain.NSNavPanelExpandedStateForSaveMode2 = true;

  system.defaults.dock.autohide = true;
  system.defaults.dock.orientation = "left";
  system.defaults.dock.showhidden = true;

  system.defaults.finder.AppleShowAllExtensions = true;
  system.defaults.finder.QuitMenuItem = true;
  system.defaults.finder.FXEnableExtensionChangeWarning = false;

  system.defaults.trackpad.Clicking = true;
  # system.defaults.trackpad.TrackpadThreeFingerDrag = true;

  system.keyboard.enableKeyMapping = true;
  system.keyboard.remapCapsLockToControl = true;

  # The platform the configuration will be used on.
  nixpkgs.hostPlatform = "aarch64-darwin";

  nixpkgs.config.allowUnfree = true;

  # nixpkgs.overlays = [ ];
  # macos
  security.pam.services.sudo_local.touchIdAuth = true;
  # Make Touch ID work for sudo inside Rex/tmux panes.
  security.pam.services.sudo_local.reattach = true;

  fonts.packages = [ pkgs.nerd-fonts.hack ];

  environment.defaultPackages = [
    pkgs.watch
    pkgs.tree
  ];

  homebrew = {
    enable = true;
    onActivation = {
      autoUpdate = true;
      cleanup = "zap";
      upgrade = true;
    };
    taps = [
      "nkzw-tech/tap"
      "silverstein/tap"
    ];
    casks = [
      # "amneziavpn"
      # "antinote"
      "anydesk"
      "bitwarden"
      "chatgpt"
      # "cmux"
      "epic-games"
      "firefox"
      "google-chrome"
      # "handy"
      "iina"
      # "imazing"
      "microsoft-teams"
      "silverstein/tap/minutes"
      # "nkzw-tech/tap/codiff"
      "nordvpn"
      "obsidian"
      "onedrive"
      "orbstack"
      # "outline-manager"
      "quicklook-video"
      "raycast"
      "samsung-magician"
      "spotify"
      "tailscale-app"
      # "telegram"
      "transmission"
      "vmware-fusion"
      "windows-app"
      "zed"
      "zoom"
    ];
  };
}
