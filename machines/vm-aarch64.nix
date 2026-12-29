# Based on https://github.com/mitchellh/nixos-config
{
  pkgs,
  ...
}:
{
  imports = [ ./hardware/vm-aarch64.nix ];
  nix = {
    package = pkgs.nix;
    extraOptions = ''
      experimental-features = nix-command flakes
      keep-outputs = true
      keep-derivations = true
    '';

    # Hard-link identical files in the store to save space.
    settings.auto-optimise-store = true;

    # Garbage collect old generations on a schedule.
    gc = {
      automatic = true;
      dates = "weekly";
      options = "--delete-older-than 14d";
    };
  };

  # Setup qemu so we can run x86_64 binaries
  boot.binfmt.emulatedSystems = [ "x86_64-linux" ];

  # Use the systemd-boot EFI boot loader.
  boot.loader.systemd-boot.enable = true;
  boot.loader.systemd-boot.configurationLimit = 16;
  boot.loader.efi.canTouchEfiVariables = true;

  # VMware, Parallels both only support this being 0 otherwise you see
  # "error switching console mode" on boot.
  boot.loader.systemd-boot.consoleMode = "0";

  # Define your hostname.
  networking.hostName = "dev";

  # Set your timezone.
  time.timeZone = "Asia/Nicosia";

  networking.networkmanager.enable = true;
  networking.networkmanager.dns = "none";
  networking.nameservers = [ "8.8.8.8" "8.8.4.4" ];
  # Static IP outside Fusion NAT DHCP pool (192.168.234.128-254).
  networking.networkmanager.ensureProfiles.profiles."enp2s0" = {
    connection = {
      id = "enp2s0";
      type = "ethernet";
      interface-name = "enp2s0";
      autoconnect = true;
    };
    ipv4 = {
      method = "manual";
      address1 = "192.168.234.10/24,192.168.234.2";
      dns = "8.8.8.8;8.8.4.4";
      may-fail = false;
    };
    ipv6.method = "disabled";
  };

  # Lots of stuff that uses aarch64 that claims doesn't work, but actually works.
  nixpkgs.config.allowUnfree = true;
  nixpkgs.config.allowUnsupportedSystem = true;

  # This works through our custom module imported above
  virtualisation.vmware.guest.enable = true;
  # The guest module mounts its drag-and-drop helper with type "fuse", but NixOS 26.11
  # ships only mount.fuse3.
  system.fsPackages = [
    (pkgs.runCommand "mount-fuse" { } ''
      mkdir -p $out/bin
      ln -s ${pkgs.lib.getBin pkgs.fuse3}/bin/mount.fuse3 $out/bin/mount.fuse
    '')
  ];

  # Share our host filesystem
  fileSystems."/host" = {
    fsType = "fuse./run/current-system/sw/bin/vmhgfs-fuse";
    device = ".host:/";
    options = [
      "umask=22"
      "uid=1000"
      "gid=1000"
      "allow_other"
      "auto_unmount"
      "defaults"
    ];
  };

  # Don't require password for sudo
  security.sudo.wheelNeedsPassword = false;

  programs.zsh.enable = true;
  programs.ssh.startAgent = true;
  # Virtualization settings
  virtualisation.docker.enable = true;

  # Select internationalization properties.
  i18n = {
    defaultLocale = "en_US.UTF-8";
    inputMethod = {
      enable = true;
      type = "fcitx5";
      fcitx5.addons = with pkgs; [
        fcitx5-gtk
        fcitx5-hangul
        fcitx5-mozc
      ];
    };
  };

  # Define a user account. Don't forget to set a password with ‘passwd’.
  users.mutableUsers = false;

  fonts = {
    fontDir.enable = true;
    packages = [ pkgs.nerd-fonts.hack ];
  };

  environment.systemPackages = with pkgs; [
    gnumake
    killall
    xclip
    pass
    ghostty.terminfo
  ];

  services.desktopManager.gnome.enable = true;
  services.displayManager.gdm.enable = true;
  # Our default non-specialized desktop environment.
  services.xserver = {
    enable = true;
    xkb.layout = "us";
    updateDbusEnvironment = true;
    # displayManager.sessionCommands = ''
    #   ${lib.getBin pkgs.dbus}/bin/dbus-update-activation-environment --systemd --all
    # '';
  };
  # programs.dconf.profiles.gdm.databases = [
  #   {
  #     settings."org/gnome/desktop/interface".scaling-factor = lib.gvariant.mkUint32 2;
  #   }
  # ];

  programs.chromium = {
    enable = true;
  };
  # to allow running dynamicly linked programs, eg. uv-build
  programs.nix-ld.enable = true;
  # Enable the OpenSSH daemon.
  services.openssh.enable = true;
  services.openssh.settings.PasswordAuthentication = true;
  services.openssh.settings.PermitRootLogin = "no";

  services.gnome.gnome-keyring.enable = true;
  services.gnome.gcr-ssh-agent.enable = false;
  security.pam.services.gdm.enableGnomeKeyring = true;
  # Disable the firewall since we're in a VM and we want to make it
  # easy to visit stuff in here. We only use NAT networking anyways.
  networking.firewall.enable = false;

  system.stateVersion = "24.05";
}
