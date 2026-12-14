export function TetherLogo({ size = 18 }: { size?: number }) {
  return (
    <img
      src="/tether-logo.png"
      width={size}
      height={size}
      alt="Tether"
      draggable={false}
      style={{
        display: "block",
        width: size,
        height: size,
        objectFit: "contain",
        flexShrink: 0,
      }}
    />
  );
}
